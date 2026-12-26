// Manages supervised allowlisted Harnest CLI jobs for Studio's command terminal.
package studio

import (
	"bytes"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const maxJobOutputBytes = 256 * 1024

type jobRecord struct {
	ID      string   `json:"id"`
	Project string   `json:"project"`
	Command []string `json:"command"`
	Args    []string `json:"args"`
	Argv    []string `json:"argv"`
	Status  string   `json:"status"`
	Output  string   `json:"output"`
	Serving bool     `json:"serving"`
	Started int64    `json:"started"`

	cmd *exec.Cmd
	buf bytes.Buffer
}

type jobManager struct {
	server *Server
	mu     sync.Mutex
	order  []string
	jobs   map[string]*jobRecord
}

// newJobManager creates an empty supervised job registry bound to server.
func newJobManager(server *Server) jobManager {
	return jobManager{server: server, jobs: map[string]*jobRecord{}}
}

// resolveCLIBinary returns the configured CLI executable or the current running binary.
func (s *Server) resolveCLIBinary() (string, error) {
	if strings.TrimSpace(s.cfg.CLIBinary) != "" {
		return s.cfg.CLIBinary, nil
	}
	return os.Executable()
}

// handleJobsList returns snapshots of all Studio jobs in creation order.
func (s *Server) handleJobsList(w http.ResponseWriter, _ *http.Request) {
	s.jobs.mu.Lock()
	list := make([]jobRecord, 0, len(s.jobs.order))
	for _, id := range s.jobs.order {
		j := s.jobs.jobs[id]
		snap := *j
		snap.Output = boundedTail(j.buf.String(), maxJobOutputBytes)
		snap.cmd = nil
		list = append(list, snap)
	}
	s.jobs.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"jobs": list})
}

// handleCommand validates an allowlisted Studio action and launches the Harnest CLI subprocess.
func (s *Server) handleCommand(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Action         string `json:"action"`
		Project        string `json:"project"`
		Name           string `json:"name"`
		Directory      string `json:"directory"`
		Language       string `json:"language"`
		Profile        string `json:"profile"`
		EvalTrajectory string `json:"eval_trajectory"`
		Port           int    `json:"port"`
		Input          string `json:"input"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	args, projectID, serving, err := s.buildCommandArgs(body.Action, body.Project, body.Name, body.Directory, body.Language, body.Profile, body.EvalTrajectory, body.Port, body.Input)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	job, err := s.jobs.start(projectID, s.withPackArgs(body.Action, args), serving)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, job)
}

// buildCommandArgs maps allowlisted Studio actions to explicit Harnest CLI arguments without a shell.
func (s *Server) buildCommandArgs(
	action, project, name, directory, language, profile, trajectory string, port int, input string,
) ([]string, string, bool, error) {
	switch action {
	case "init":
		if s.cfg.AgentPack {
			language, profile = "", ""
		}
		return buildInitArgs(s.workspace, directory, name, language, profile)
	case "doctor":
		return []string{"doctor"}, project, false, nil
	case "eval":
		return s.buildEvalArgs(project, trajectory)
	case "serve":
		return s.buildServeArgs(project, port)
	default:
		return s.buildProjectCommandArgs(action, project, input)
	}
}

// withPackArgs forwards Studio's packs to commands that create or build an agent, so its rules are never dropped.
func (s *Server) withPackArgs(action string, args []string) []string {
	switch action {
	case "init":
		// A company CLI applies its own pack, and init has no flag for another one.
		for _, key := range slices.Sorted(maps.Keys(s.cfg.Options)) {
			args = append(args, "--option", key+"="+s.cfg.Options[key])
		}
		return args
	case "compile", "test", "smoke", "eval", "run", "serve":
	default:
		return args
	}
	for _, dir := range s.cfg.Packs {
		args = append(args, "--governance", dir)
	}
	return args
}

// buildProjectCommandArgs builds CLI arguments for allowlisted commands targeting an existing project folder.
func (s *Server) buildProjectCommandArgs(action, project, input string) ([]string, string, bool, error) {
	dir, err := s.resolveProjectDir(project)
	if err != nil {
		return nil, "", false, err
	}
	switch action {
	case "compile":
		return []string{"compile", dir, "--output", filepath.Join(dir, ".harnest", "build")}, project, false, nil
	case "test":
		return []string{"test", dir}, project, false, nil
	case "smoke":
		return []string{"test", dir, "--smoke"}, project, false, nil
	case "sync":
		return []string{"units", "sync", "--project", dir}, project, false, nil
	case "run":
		return []string{"run", dir, input}, project, false, nil
	default:
		return nil, "", false, fmt.Errorf("unsupported Studio action %q", action)
	}
}

// buildInitArgs preserves the authoring language and profile selected in Studio.
func buildInitArgs(workspace, directory, name, language, profile string) ([]string, string, bool, error) {
	if strings.TrimSpace(name) == "" {
		return nil, "", false, fmt.Errorf("project name is required")
	}
	parent := strings.TrimSpace(directory)
	if parent == "" {
		parent = workspace
	}
	target := filepath.Join(parent, name)
	args := []string{"init", target}
	// Keep the implicit declarative scaffold while accepting every supported code root.
	switch language {
	case "", "zero-code":
	case "go", "python", "ts":
		args = append(args, "--lang", language)
	default:
		return nil, "", false, fmt.Errorf("unsupported authoring language %q", language)
	}
	if profile == "minimal" || profile == "example" {
		args = append(args, "--"+profile)
	}
	return args, projectIDForDir(workspace, target), false, nil
}

// buildEvalArgs constructs `harnest test --evals` arguments with optional strict trajectory mode.
func (s *Server) buildEvalArgs(project, trajectory string) ([]string, string, bool, error) {
	dir, err := s.resolveProjectDir(project)
	if err != nil {
		return nil, "", false, err
	}
	args := []string{"test", dir, "--evals"}
	if trajectory == "strict" {
		args = append(args, "--eval-trajectory", "strict")
	}
	return args, project, false, nil
}

// buildServeArgs validates port bounds and constructs loopback `harnest serve` arguments.
func (s *Server) buildServeArgs(project string, port int) ([]string, string, bool, error) {
	dir, err := s.resolveProjectDir(project)
	if err != nil {
		return nil, "", false, err
	}
	if port < 1024 || port > 65535 {
		return nil, "", false, fmt.Errorf("port must be between 1024 and 65535")
	}
	return []string{"serve", dir, "--port", fmt.Sprintf("%d", port)}, project, true, nil
}

// start spawns the Harnest binary and tracks output/exit state asynchronously.
func (m *jobManager) start(project string, args []string, serving bool) (jobRecord, error) {
	bin, err := m.server.resolveCLIBinary()
	if err != nil {
		return jobRecord{}, err
	}
	id, err := randomHex(6)
	if err != nil {
		return jobRecord{}, err
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = m.server.workspace
	job := &jobRecord{
		ID: id, Project: project, Command: []string{filepath.Base(bin)}, Args: args,
		Argv: append([]string{bin}, args...), Status: "running", Serving: serving, Started: time.Now().Unix(), cmd: cmd,
	}
	cmd.Stdout = &lockedWriter{mu: &m.mu, buf: &job.buf}
	cmd.Stderr = &lockedWriter{mu: &m.mu, buf: &job.buf}
	if err := cmd.Start(); err != nil {
		return jobRecord{}, err
	}
	m.mu.Lock()
	m.order = append(m.order, id)
	m.jobs[id] = job
	snap := *job
	snap.cmd = nil
	m.mu.Unlock()
	go m.waitJob(job)
	return snap, nil
}

// waitJob transitions a finished job to succeeded or failed unless already marked stopped.
func (m *jobManager) waitJob(job *jobRecord) {
	err := job.cmd.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	if job.Status == "stopped" {
		return
	}
	if err != nil {
		job.Status = "failed"
		return
	}
	job.Status = "succeeded"
}

// handleJobStop terminates one running supervised job by ID.
func (s *Server) handleJobStop(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.jobs.stop(id); err != nil {
		writeDetailError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": "stopped"})
}

// stop kills a single running job process if active.
func (m *jobManager) stop(id string) error {
	m.mu.Lock()
	job, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("job %q not found", id)
	}
	job.Status = "stopped"
	proc := job.cmd.Process
	m.mu.Unlock()
	if proc != nil {
		_ = proc.Kill()
	}
	return nil
}

// stopAll kills all active jobs during Studio shutdown.
func (m *jobManager) stopAll() {
	m.mu.Lock()
	var procs []*os.Process
	for _, job := range m.jobs {
		if job.Status == "running" && job.cmd != nil && job.cmd.Process != nil {
			job.Status = "stopped"
			procs = append(procs, job.cmd.Process)
		}
	}
	m.mu.Unlock()
	for _, p := range procs {
		_ = p.Kill()
	}
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

// Write appends subprocess output under the job manager mutex.
func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

// boundedTail trims output to the most recent maxBytes characters.
func boundedTail(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[len(s)-maxBytes:]
}
