// `harnest doctor`: checks the native Go toolchain, embedded unit SDKs, optional host unit runtimes, and project IR.
package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	sdkgo "github.com/usefused/harnest/sdk/go"
	"harnest.dev/harnest/internal/agentir"
	sdknode "harnest.dev/harnest/sdk/node"
	harnestpy "harnest.dev/harnest/sdk/python/harnest"
)

// newDoctorCommand inspects the local Go toolchain, embedded SDKs, and an optional agent directory.
func (a *application) newDoctorCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor [AGENT_DIR]",
		Short: "Diagnose the Harnest CLI, Go toolchain, unit SDKs, and optional agent bundle",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runDoctor(command, arguments)
		},
	}
}

// runDoctor reports readiness of the native Go Harnest environment without installing dependencies.
func (a *application) runDoctor(command *cobra.Command, arguments []string) error {
	writer := command.OutOrStdout()
	fmt.Fprintf(writer, "[ok] Go CLI: harnest %s\n", a.version)
	fmt.Fprintf(writer, "[ok] Framework: %s (native Go runtime)\n", nativeFrameworkName)
	problems := a.checkDoctorGoToolchain(command, writer)
	problems += checkDoctorEmbeddedSDKs(writer)
	directory, _ := doctorProjectDirectory(arguments)
	// Validate the target or auto-detected agent bundle when present.
	if directory != "" {
		problems += a.checkDoctorLoopProject(directory, writer)
	}
	a.checkDoctorModelEnv(writer)
	// Fail with a non-zero status summary whenever any required check failed.
	if problems > 0 {
		return fmt.Errorf("doctor found %d problem(s)", problems)
	}
	fmt.Fprintln(writer, "Fused is ready.")
	return nil
}

// doctorProjectDirectory treats an explicit argument as mandatory and auto-detects config.yaml in cwd.
func doctorProjectDirectory(arguments []string) (string, error) {
	// Resolve explicit target directory arguments directly.
	if len(arguments) != 0 {
		return filepath.Abs(arguments[0])
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	// Auto-detect an agent bundle only when config.yaml exists in the current directory.
	if fileExists(filepath.Join(cwd, "config.yaml")) {
		return cwd, nil
	}
	return "", nil
}

// checkDoctorGoToolchain confirms the go compiler binary is available on PATH and reports its version.
func (a *application) checkDoctorGoToolchain(command *cobra.Command, writer io.Writer) int {
	goBin, err := a.system.lookPath("go")
	if err != nil || strings.TrimSpace(goBin) == "" {
		fmt.Fprintln(writer, "[fail] Go toolchain: not found on PATH")
		return 1
	}
	proc := a.system.commandContext(command.Context(), goBin, "version")
	out, err := proc.Output()
	if err != nil {
		fmt.Fprintf(writer, "[fail] Go toolchain (%s): %v\n", goBin, err)
		return 1
	}
	fmt.Fprintf(writer, "[ok] Go toolchain: %s (%s)\n", strings.TrimSpace(string(out)), goBin)
	return 0
}

// checkDoctorEmbeddedSDKs verifies embedded Go, Node, and Python unit SDK assets extract cleanly.
func checkDoctorEmbeddedSDKs(writer io.Writer) int {
	tmp, err := os.MkdirTemp("", "harnest-doctor-sdk-*")
	if err != nil {
		fmt.Fprintf(writer, "[fail] Embedded unit SDKs: %v\n", err)
		return 1
	}
	defer os.RemoveAll(tmp)
	problems := 0
	problems += verifyEmbeddedSDK(writer, "Go", func() error { return sdkgo.ExtractTo(filepath.Join(tmp, "go")) })
	problems += verifyEmbeddedSDK(writer, "Node", func() error { return sdknode.ExtractTo(filepath.Join(tmp, "node")) })
	problems += verifyEmbeddedSDK(writer, "Python", func() error { return harnestpy.ExtractAllTo(filepath.Join(tmp, "py", "harnest")) })
	return problems
}

// verifyEmbeddedSDK extracts one embedded unit SDK and reports [ok] or [fail].
func verifyEmbeddedSDK(writer io.Writer, label string, extract func() error) int {
	if err := extract(); err != nil {
		fmt.Fprintf(writer, "[fail] Embedded %s unit SDK: %v\n", label, err)
		return 1
	}
	fmt.Fprintf(writer, "[ok] Embedded %s unit SDK: available\n", label)
	return 0
}

// checkDoctorLoopProject validates config.yaml, declarative IR (when applicable), and optional host unit runtimes.
func (a *application) checkDoctorLoopProject(directory string, writer io.Writer) int {
	bundle, err := loadAgentBundle(directory)
	if err != nil {
		fmt.Fprintf(writer, "[fail] Config: %v\n", err)
		return 1
	}
	fmt.Fprintf(writer, "[ok] Config: %s (%s)\n", bundle.Config.Metadata.Name, directory)
	problems := checkDoctorLoopIR(bundle.Directory, bundle.Config.Metadata.Name, writer)
	problems += a.checkOptionalUnitRuntime(bundle.Directory, writer, "Python", []string{".py"}, []string{"python3", "python"})
	problems += a.checkOptionalUnitRuntime(bundle.Directory, writer, "Node.js", []string{".ts", ".js"}, []string{"node"})
	return problems
}

// checkDoctorLoopIR validates zero-code declarative agent IR deeply when agent.go is absent.
func checkDoctorLoopIR(bundleDir, agentName string, writer io.Writer) int {
	if hasNativeGoApp(bundleDir) {
		fmt.Fprintln(writer, "[ok] Agent entrypoint: Go app (agent.go)")
		return 0
	}
	if !fileExists(filepath.Join(bundleDir, "instructions.md")) {
		fmt.Fprintln(writer, "[fail] Agent IR: missing instructions.md or agent.go")
		return 1
	}
	doc, err := agentir.LoadDeclarativeBundle(bundleDir, agentName)
	if err != nil {
		fmt.Fprintf(writer, "[fail] Agent IR: %v\n", err)
		return 1
	}
	if err := doc.ValidateDeep(); err != nil {
		fmt.Fprintf(writer, "[fail] Agent IR validation: %v\n", err)
		return 1
	}
	fmt.Fprintln(writer, "[ok] Agent IR: valid declarative bundle")
	return 0
}

// checkOptionalUnitRuntime checks for a host interpreter only when matching unit files exist in the project.
func (a *application) checkOptionalUnitRuntime(bundleDir string, writer io.Writer, label string, suffixes, candidates []string) int {
	if !hasUnitFilesWithSuffixes(bundleDir, suffixes) {
		fmt.Fprintf(writer, "[ok] %s unit runtime: not required\n", label)
		return 0
	}
	for _, name := range candidates {
		// Accept the first matching host executable discovered on PATH.
		if path, err := a.system.lookPath(name); err == nil && strings.TrimSpace(path) != "" {
			fmt.Fprintf(writer, "[ok] %s unit runtime: %s\n", label, path)
			return 0
		}
	}
	fmt.Fprintf(writer, "[fail] %s unit runtime: units detected (%s) but %s not found on PATH\n", label, strings.Join(suffixes, ","), strings.Join(candidates, "/"))
	return 1
}

// hasUnitFilesWithSuffixes reports whether tools, tasks, cron, or lifecycle contain any file matching suffixes.
func hasUnitFilesWithSuffixes(bundleDir string, suffixes []string) bool {
	for _, sub := range []string{"tools", "tasks", "cron", "lifecycle"} {
		dir := filepath.Join(bundleDir, sub)
		if hasMatchingFiles(dir, func(name string) bool { return matchesAnySuffix(name, suffixes) }) {
			return true
		}
	}
	return false
}

// matchesAnySuffix reports whether name ends with any suffix in suffixes.
func matchesAnySuffix(name string, suffixes []string) bool {
	for _, suffix := range suffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

// checkDoctorModelEnv warns when no standard model provider environment variable is configured.
func (a *application) checkDoctorModelEnv(writer io.Writer) {
	keys := []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "OPENAI_BASE_URL"}
	var present []string
	for _, key := range keys {
		if strings.TrimSpace(a.system.getenv(key)) != "" {
			present = append(present, key)
		}
	}
	if len(present) > 0 {
		fmt.Fprintf(writer, "[ok] Model environment: %s\n", strings.Join(present, ", "))
		return
	}
	fmt.Fprintln(writer, "[warn] Model environment: none of OPENAI_API_KEY, ANTHROPIC_API_KEY, GEMINI_API_KEY, GOOGLE_API_KEY, OPENAI_BASE_URL are set")
}
