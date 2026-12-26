// Package pythonhost finds a Python interpreter that Harnest supports on the user's machine.
package pythonhost

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// Oldest supported Python release.
const (
	minMajor = 3
	minMinor = 13
)

// Minimum is the oldest supported version as people write it.
const Minimum = "3.13"

// checkTimeout keeps a broken interpreter from blocking a build.
const checkTimeout = 10 * time.Second

// versionPattern reads the output of `python --version`.
var versionPattern = regexp.MustCompile(`^Python (\d+)\.(\d+)\S*`)

// checked remembers each interpreter's problem, because every worker start asks again.
var checked sync.Map

// Find returns the first supported interpreter on PATH. macOS and many Linux releases still have an older python3, so
// it also looks for the names of newer releases.
func Find() (string, error) {
	var tooOld error
	for _, name := range []string{"python3", "python3.14", "python3.13", "python"} {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		problem := Check(path)
		if problem == nil {
			return path, nil
		}
		// The first interpreter is the one that the user expects, so its version explains the most.
		if tooOld == nil {
			tooOld = problem
		}
	}
	if tooOld != nil {
		return "", tooOld
	}
	return "", fmt.Errorf("no Python interpreter found on PATH; install Python %s or newer, or set HARNEST_PYTHON", Minimum)
}

// Check returns an error when the interpreter is older than Harnest supports. An unknown version passes, because the
// SDK checks it again when it starts.
func Check(path string) error {
	if problem, known := checked.Load(path); known {
		err, _ := problem.(error)
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	// A wrapper that cannot say its version may still work.
	if err != nil {
		return nil
	}
	problem := checkVersion(path, string(out))
	checked.Store(path, problemOrFalse(problem))
	return problem
}

// problemOrFalse gives sync.Map a value for "no problem", since it keeps no typed nil.
func problemOrFalse(err error) any {
	if err == nil {
		return false
	}
	return err
}

// checkVersion compares the output of `python --version` with the oldest supported release.
func checkVersion(path, output string) error {
	match := versionPattern.FindStringSubmatch(output)
	// Other output says nothing about the version.
	if match == nil {
		return nil
	}
	major, _ := strconv.Atoi(match[1])
	minor, _ := strconv.Atoi(match[2])
	if major > minMajor || major == minMajor && minor >= minMinor {
		return nil
	}
	return fmt.Errorf("Harnest needs Python %s or newer, and %s is %s; install a newer one, then use a .venv or set HARNEST_PYTHON", Minimum, path, match[0])
}
