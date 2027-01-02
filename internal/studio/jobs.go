// Runs Harnest commands for Studio's terminal: one at a time per project, with bounded output and a time limit.
package studio

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	maxJobOutputBytes = 256 * 1024
	maxFinishedJobs   = 20
	jobTimeout        = 15 * time.Minute
	// stopGrace is how long a command may clean up before it is ended.
	stopGrace = 3 * time.Second
)

// jobRecord is what the browser sees of a command.
type jobRecord struct {
	ID       string   `json:"id"`
	Project  string   `json:"project"`
	Command  []string `json:"command"`
	Args     []string `json:"args"`
	Argv     []string `json:"argv"`
	Status   string   `json:"status"`
	ExitCode *int     `json:"exit_code"`
	Output   string   `json:"output"`
	Serving  bool     `json:"serving"`
	Started  int64    `json:"started"`
}

// job adds the running process to its record.
type job struct {
	record  jobRecord
	command *exec.Cmd
	output  tailBuffer
	done    chan struct{}
}

type jobManager struct {
	server *Server
	mu     sync.Mutex
	order  []string
	jobs   map[string]*job
}

// newJobManager creates an empty job list for the server.
func newJobManager(server *Server) *jobManager {
	return &jobManager{server: server, jobs: map[string]*job{}}
}

// resolveCLIBinary returns the configured Harnest executable, or the one that runs Studio.
func (s *Server) resolveCLIBinary() (string, error) {
	if strings.TrimSpace(s.cfg.CLIBinary) != "" {
		return s.cfg.CLIBinary, nil
	}
	return os.Executable()
}

// listJobs returns the commands in the order they started.
func (s *Server) listJobs(*http.Request) (any, error) {
	s.jobs.mu.Lock()
	defer s.jobs.mu.Unlock()
	list := make([]jobRecord, 0, len(s.jobs.order))
	for _, id := range s.jobs.order {
		list = append(list, s.jobs.jobs[id].snapshot())
	}
	return map[string]any{"jobs": list}, nil
}

// runCommand starts one of the actions the browser offers.
func (s *Server) runCommand(_ *http.Request, body commandRequest) (any, error) {
	args, projectID, serving, err := s.buildCommandArgs(body)
	if err != nil {
		return nil, err
	}
	job, err := s.jobs.start(projectID, args, serving)
	if err != nil {
		return nil, err
	}
	return job, nil
}

// snapshot copies the record with the latest output. The caller holds the manager's lock.
func (j *job) snapshot() jobRecord {
	record := j.record
	record.Output = j.output.String()
	return record
}

// start runs Harnest for a project with the credentials of that project's connections.
func (m *jobManager) start(project string, args []string, serving bool) (jobRecord, error) {
	bin, err := m.server.resolveCLIBinary()
	if err != nil {
		return jobRecord{}, err
	}
	id, err := randomHex(6)
	if err != nil {
		return jobRecord{}, err
	}
	bindings, err := m.server.projectBindings(project)
	if err != nil {
		return jobRecord{}, err
	}
	command := exec.Command(bin, args...)
	command.Dir = m.server.workspace
	command.Env = append(os.Environ(), bindings.environment()...)
	isolateProcess(command)
	started := &job{command: command, done: make(chan struct{}), record: jobRecord{
		ID: id, Project: project, Command: []string{filepath.Base(bin)}, Args: args, Argv: append([]string{bin}, args...),
		Status: "running", Serving: serving, Started: time.Now().Unix(),
	}}
	started.output.secrets = bindings.secrets()
	command.Stdout, command.Stderr = &started.output, &started.output
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.requireIdle(project, serving); err != nil {
		return jobRecord{}, err
	}
	if err := command.Start(); err != nil {
		return jobRecord{}, fmt.Errorf("start Harnest: %w", err)
	}
	m.prune()
	m.order = append(m.order, id)
	m.jobs[id] = started
	go m.wait(started)
	return started.snapshot(), nil
}

// requireIdle refuses a second command in a project, because both would change the same files.
func (m *jobManager) requireIdle(project string, serving bool) error {
	for _, other := range m.jobs {
		if other.record.Status == "running" && other.record.Project == project && other.record.Serving == serving {
			return conflict("Wait for the running command, or stop it first.")
		}
	}
	return nil
}

// ensureStopped makes sure that neither a command nor a running agent uses files that are about to move.
func (m *jobManager) ensureStopped(project string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.requireIdle(project, true); err != nil {
		return conflict("Stop the running agent before moving or deleting its files.")
	}
	return m.requireIdle(project, false)
}

// prune forgets the oldest finished commands.
func (m *jobManager) prune() {
	finished := 0
	for _, existing := range m.jobs {
		if existing.record.Status != "running" {
			finished++
		}
	}
	m.order = slices.DeleteFunc(m.order, func(id string) bool {
		if finished < maxFinishedJobs || m.jobs[id].record.Status == "running" {
			return false
		}
		finished--
		delete(m.jobs, id)
		return true
	})
}

// wait records how a command ended. Only a server may run without a time limit.
func (m *jobManager) wait(running *job) {
	if !running.record.Serving {
		limit := time.AfterFunc(jobTimeout, func() {
			_, _ = running.output.Write([]byte("\nThe command was stopped after 15 minutes.\n"))
			_ = m.stop(running.record.ID)
		})
		defer limit.Stop()
	}
	err := running.command.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	code := running.command.ProcessState.ExitCode()
	running.record.ExitCode = &code
	// A stopped command keeps that status, whatever its exit code says.
	if running.record.Status == "running" {
		running.record.Status = "succeeded"
		if err != nil {
			running.record.Status = "failed"
		}
	}
	close(running.done)
}

// stopJob ends the command that the user selected.
func (s *Server) stopJob(r *http.Request) (any, error) {
	id := r.PathValue("id")
	if err := s.jobs.stop(id); err != nil {
		return nil, err
	}
	record, _ := s.jobs.find(id)
	return record, nil
}

// find returns the current record of a command.
func (m *jobManager) find(id string) (jobRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	found, ok := m.jobs[id]
	if !ok {
		return jobRecord{}, false
	}
	return found.snapshot(), true
}

// stop ends a command and everything it started. A finished command stays as it is.
func (m *jobManager) stop(id string) error {
	m.mu.Lock()
	running, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return notFound("This command is no longer known.")
	}
	active := running.record.Status == "running"
	if active {
		running.record.Status = "stopped"
	}
	m.mu.Unlock()
	if !active {
		return nil
	}
	terminateProcess(running.command, false)
	select {
	case <-running.done:
	case <-time.After(stopGrace):
		terminateProcess(running.command, true)
	}
	return nil
}

// stopAll ends every command when Studio closes.
func (m *jobManager) stopAll() {
	m.mu.Lock()
	ids := slices.Clone(m.order)
	m.mu.Unlock()
	var stopping sync.WaitGroup
	for _, id := range ids {
		stopping.Go(func() { _ = m.stop(id) })
	}
	stopping.Wait()
}

// tailBuffer keeps the end of a command's output and hides the credentials it was started with.
type tailBuffer struct {
	mu      sync.Mutex
	data    []byte
	secrets []string
}

// Write appends output and drops the oldest part beyond the limit.
func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	// Trimming in halves avoids copying the whole buffer for every line.
	if len(b.data) > 2*maxJobOutputBytes {
		b.data = append([]byte(nil), b.data[len(b.data)-maxJobOutputBytes:]...)
	}
	return len(p), nil
}

// String returns the output without credentials.
func (b *tailBuffer) String() string {
	b.mu.Lock()
	text := string(b.data)
	b.mu.Unlock()
	for _, secret := range b.secrets {
		text = strings.ReplaceAll(text, secret, "[redacted]")
	}
	if len(text) > maxJobOutputBytes {
		text = text[len(text)-maxJobOutputBytes:]
	}
	return strings.ToValidUTF8(text, "")
}
