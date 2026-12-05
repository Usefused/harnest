// Discovers host Python interpreters across PATH, Windows launcher output, and standard install roots.

package main

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var (
	dottedPythonVersionPattern  = regexp.MustCompile(`(?:^|[^0-9])(3)\.([0-9]{1,2})(?:[^0-9]|$)`)
	compactPythonVersionPattern = regexp.MustCompile(`(?i)python(3)([0-9]{2})(?:[^0-9]|$)`)
)

type versionedPythonCandidate struct {
	path  string
	tag   string
	major int
	minor int
	known bool
}

// bootstrapCandidatesForOS returns PATH command names ordered for the active host OS.
func bootstrapCandidatesForOS(goos string) []string {
	// On Windows, python.exe is registered by standard installers while python3.exe is often a Store stub.
	if goos == "windows" {
		return []string{"python3.14", "python3.13", "python3.12", "python3.11", "python", "python3"}
	}
	// On Unix, prefer versioned commands ahead of generic python3 so older system interpreters do not shadow them.
	return []string{"python3.14", "python3.13", "python3.12", "python3.11", "python3", "python"}
}

// canonicalExecutableKey normalizes an executable path for deduplication on the target OS.
func canonicalExecutableKey(executable, goos string) string {
	cleaned := filepath.Clean(strings.TrimSpace(executable))
	// Windows filesystem paths are case-insensitive, so normalize case before deduplicating.
	if goos == "windows" {
		return strings.ToLower(cleaned)
	}
	return cleaned
}

// isWindowsAppsAlias reports whether path points to a Microsoft Store App Execution Alias for Python.
func isWindowsAppsAlias(path string) bool {
	normalized := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(path), `\`, "/"))
	// Only match Python executables inside the WindowsApps alias folder so regular installs are unaffected.
	if !strings.Contains(normalized, "/microsoft/windowsapps/") {
		return false
	}
	base := normalized[strings.LastIndex(normalized, "/")+1:]
	return strings.HasPrefix(base, "python")
}

// findAllPathCandidates walks every directory in pathValue so earlier Store stubs never shadow later real interpreters.
func findAllPathCandidates(pathValue string, names []string, pathSep byte, isWindows bool) []string {
	directories := splitPathDirectories(pathValue, pathSep)
	var primary, deferred []string
	seen := make(map[string]struct{})
	goos := "linux"
	// Use Windows path normalization rules whenever scanning Windows PATH semantics.
	if isWindows {
		goos = "windows"
	}
	for _, name := range names {
		filename := candidateFilename(name, isWindows)
		for _, directory := range directories {
			candidate := filepath.Join(directory, filename)
			// Skip nonexistent entries and directories before recording or deduplicating.
			if !existingFile(candidate) {
				continue
			}
			key := canonicalExecutableKey(candidate, goos)
			if executableAlreadyChecked(seen, key) {
				continue
			}
			// Defer WindowsApps aliases behind real executables so uninstalled Store stubs never shadow real installs.
			if isWindows && isWindowsAppsAlias(candidate) {
				deferred = append(deferred, candidate)
				continue
			}
			primary = append(primary, candidate)
		}
	}
	return append(primary, deferred...)
}

// splitPathDirectories splits a PATH string into trimmed non-empty directory entries.
func splitPathDirectories(pathValue string, pathSep byte) []string {
	parts := strings.Split(pathValue, string(pathSep))
	directories := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.Trim(strings.TrimSpace(part), `"`)
		// Skip empty segments created by leading, trailing, or repeated PATH separators.
		if trimmed == "" {
			continue
		}
		directories = append(directories, trimmed)
	}
	return directories
}

// candidateFilename adds the Windows executable suffix when the candidate name has no extension.
func candidateFilename(name string, isWindows bool) string {
	// Windows executables require .exe when probing directories directly without exec.LookPath.
	if isWindows && !strings.HasSuffix(strings.ToLower(name), ".exe") {
		return name + ".exe"
	}
	return name
}

// existingFile reports whether path exists on disk and is not a directory.
func existingFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// parsePyLauncherList extracts interpreter paths from `py -0p` output, ordered newest supported version first.
func parsePyLauncherList(output string) []string {
	var candidates []versionedPythonCandidate
	for _, line := range strings.Split(output, "\n") {
		candidate, ok := parsePyLauncherLine(line)
		// Skip headers, blank lines, and non-executable notices from py.exe.
		if !ok {
			continue
		}
		candidates = append(candidates, candidate)
	}
	return sortVersionedPythonCandidates(candidates, "windows")
}

// parsePyLauncherLine parses one `py -0p` entry into a versioned executable candidate.
func parsePyLauncherLine(line string) (versionedPythonCandidate, bool) {
	trimmed := strings.TrimSpace(line)
	// Valid py -0p entries always begin with a version flag such as -V:3.14 or -3.12-64.
	if !strings.HasPrefix(trimmed, "-") {
		return versionedPythonCandidate{}, false
	}
	tag, remainder, found := splitLeadingToken(trimmed)
	// Reject malformed entries that have a tag without an interpreter path.
	if !found {
		return versionedPythonCandidate{}, false
	}
	path := extractPyLauncherPath(remainder)
	// Ignore placeholder entries such as "(not installed)" that do not reference a Python executable.
	if !looksLikeWindowsPythonExecutable(path) {
		return versionedPythonCandidate{}, false
	}
	return newVersionedPythonCandidate(path, tag), true
}

// splitLeadingToken splits a trimmed line into its first whitespace-delimited token and trimmed remainder.
func splitLeadingToken(value string) (string, string, bool) {
	index := strings.IndexAny(value, " \t")
	// Require whitespace separating the version tag from the executable path.
	if index <= 0 {
		return "", "", false
	}
	return value[:index], strings.TrimSpace(value[index+1:]), true
}

// extractPyLauncherPath strips py.exe's optional default marker (*) and quotes around an executable path.
func extractPyLauncherPath(remainder string) string {
	trimmed := strings.TrimSpace(remainder)
	// Strip the default-interpreter asterisk when py -0p marks the active Python.
	if strings.HasPrefix(trimmed, "*") {
		trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "*"))
	}
	return strings.Trim(trimmed, `"`)
}

// looksLikeWindowsPythonExecutable filters out non-path notices from py.exe output.
func looksLikeWindowsPythonExecutable(path string) bool {
	lower := strings.ToLower(strings.TrimSpace(path))
	// Require a .exe path so status notes or Store prompts are never treated as executables.
	if lower == "" || !strings.HasSuffix(lower, ".exe") {
		return false
	}
	return strings.Contains(lower, "python")
}

// newVersionedPythonCandidate annotates a discovered path with parsed version metadata for ranking.
func newVersionedPythonCandidate(path, tag string) versionedPythonCandidate {
	major, minor, known := parsePythonVersionRank(tag)
	// Fall back to parsing the path itself when the tag omits a version (e.g. directory scans).
	if !known {
		major, minor, known = parsePythonVersionRank(path)
	}
	return versionedPythonCandidate{
		path:  path,
		tag:   tag,
		major: major,
		minor: minor,
		known: known,
	}
}

// parsePythonVersionRank extracts a Python 3.x version from a launcher tag, registry key, or install path.
func parsePythonVersionRank(text string) (int, int, bool) {
	if matches := dottedPythonVersionPattern.FindStringSubmatch(text); len(matches) == 3 {
		return parseVersionMatch(matches[1], matches[2])
	}
	if matches := compactPythonVersionPattern.FindStringSubmatch(text); len(matches) == 3 {
		return parseVersionMatch(matches[1], matches[2])
	}
	return 0, 0, false
}

// parseVersionMatch converts matched major and minor digits into integers.
func parseVersionMatch(majorText, minorText string) (int, int, bool) {
	major, errMajor := strconv.Atoi(majorText)
	minor, errMinor := strconv.Atoi(minorText)
	// Reject unparseable numbers defensively even though patterns restrict matches to digits.
	if errMajor != nil || errMinor != nil {
		return 0, 0, false
	}
	return major, minor, true
}

// sortVersionedPythonCandidates orders real interpreters ahead of WindowsApps aliases and newest 3.x first.
func sortVersionedPythonCandidates(candidates []versionedPythonCandidate, goos string) []string {
	ordered := append([]versionedPythonCandidate(nil), candidates...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return compareVersionedPythonCandidates(ordered[i], ordered[j])
	})
	paths := make([]string, 0, len(ordered))
	seen := make(map[string]struct{}, len(ordered))
	for _, item := range ordered {
		key := canonicalExecutableKey(item.path, goos)
		// Deduplicate case-insensitively on Windows while keeping the highest-ranked occurrence.
		if executableAlreadyChecked(seen, key) {
			continue
		}
		paths = append(paths, item.path)
	}
	return paths
}

// compareVersionedPythonCandidates ranks candidate i ahead of j by alias status, support tier, and version.
func compareVersionedPythonCandidates(left, right versionedPythonCandidate) bool {
	leftAlias, rightAlias := isWindowsAppsAlias(left.path), isWindowsAppsAlias(right.path)
	// Prefer direct installations over WindowsApps Store aliases.
	if leftAlias != rightAlias {
		return !leftAlias
	}
	leftRank, rightRank := candidateSupportTier(left), candidateSupportTier(right)
	// Prefer supported 3.11+ versions ahead of unknown-version executables and older 3.x installs.
	if leftRank != rightRank {
		return leftRank > rightRank
	}
	// Within the same tier, prefer newer minor versions (e.g. 3.14 before 3.12).
	if left.known && right.known && left.minor != right.minor {
		return left.minor > right.minor
	}
	return false
}

// candidateSupportTier groups interpreters into supported 3.11+ (2), unknown (1), and older <3.11 (0).
func candidateSupportTier(candidate versionedPythonCandidate) int {
	// Unknown-version paths (such as conda/bin/python.exe) are tried after explicit 3.11+ versions.
	if !candidate.known {
		return 1
	}
	// Prefer Python 3.11-3.14 over older unsupported releases.
	if candidate.major == 3 && candidate.minor >= 11 {
		return 2
	}
	return 0
}

// standardWindowsPythonCandidates scans common Windows Python installation directories when PATH lookup misses them.
func standardWindowsPythonCandidates(getenv func(string) string, homeDir string) []string {
	var candidates []versionedPythonCandidate
	for _, pattern := range standardWindowsPythonGlobs(getenv, homeDir) {
		matches, err := filepath.Glob(pattern)
		// Ignore malformed or inaccessible glob patterns and continue probing remaining roots.
		if err != nil {
			continue
		}
		for _, match := range matches {
			// Include only existing executable files, skipping directories with matching names.
			if existingFile(match) {
				candidates = append(candidates, newVersionedPythonCandidate(match, ""))
			}
		}
	}
	for _, direct := range standardWindowsDirectPythons(getenv, homeDir) {
		// Include well-known conda, scoop, and Python Install Manager executables that exist on disk.
		if existingFile(direct) {
			candidates = append(candidates, newVersionedPythonCandidate(direct, ""))
		}
	}
	return sortVersionedPythonCandidates(candidates, "windows")
}

// standardWindowsPythonGlobs builds glob patterns for official, pymanager, uv, and Harnest Windows install roots.
func standardWindowsPythonGlobs(getenv func(string) string, homeDir string) []string {
	var patterns []string
	if localAppData := strings.TrimSpace(getenv("LOCALAPPDATA")); localAppData != "" {
		patterns = append(patterns,
			filepath.Join(localAppData, "Programs", "Python", "Python3*", "python.exe"),
			filepath.Join(localAppData, "Python", "pythoncore-3.*", "python.exe"),
			filepath.Join(localAppData, "Python", "*", "python.exe"),
			filepath.Join(localAppData, "uv", "python", "*", "python.exe"),
		)
	}
	if appData := strings.TrimSpace(getenv("APPDATA")); appData != "" {
		patterns = append(patterns, filepath.Join(appData, "uv", "python", "*", "python.exe"))
	}
	if programFiles := strings.TrimSpace(getenv("ProgramFiles")); programFiles != "" {
		patterns = append(patterns, filepath.Join(programFiles, "Python3*", "python.exe"))
	}
	if programFilesX86 := strings.TrimSpace(getenv("ProgramFiles(x86)")); programFilesX86 != "" {
		patterns = append(patterns, filepath.Join(programFilesX86, "Python3*", "python.exe"))
	}
	if systemDrive := strings.TrimSpace(getenv("SystemDrive")); systemDrive != "" {
		patterns = append(patterns, filepath.Join(systemDrive+string(os.PathSeparator), "Python3*", "python.exe"))
	}
	if trimmedHome := strings.TrimSpace(homeDir); trimmedHome != "" {
		patterns = append(patterns,
			filepath.Join(trimmedHome, ".harnest", "python", "*", "python.exe"),
			filepath.Join(trimmedHome, ".pyenv", "pyenv-win", "versions", "3.*", "python.exe"),
		)
	}
	return patterns
}

// standardWindowsDirectPythons lists fixed Windows paths for pymanager shims, Conda, and Scoop installs.
func standardWindowsDirectPythons(getenv func(string) string, homeDir string) []string {
	var paths []string
	if localAppData := strings.TrimSpace(getenv("LOCALAPPDATA")); localAppData != "" {
		paths = append(paths,
			filepath.Join(localAppData, "Python", "bin", "python3.14.exe"),
			filepath.Join(localAppData, "Python", "bin", "python3.13.exe"),
			filepath.Join(localAppData, "Python", "bin", "python3.12.exe"),
			filepath.Join(localAppData, "Python", "bin", "python3.11.exe"),
			filepath.Join(localAppData, "Python", "bin", "python.exe"),
			filepath.Join(localAppData, "miniconda3", "python.exe"),
			filepath.Join(localAppData, "anaconda3", "python.exe"),
			filepath.Join(localAppData, "miniforge3", "python.exe"),
			filepath.Join(localAppData, "Continuum", "anaconda3", "python.exe"),
		)
	}
	if trimmedHome := strings.TrimSpace(homeDir); trimmedHome != "" {
		paths = append(paths,
			filepath.Join(trimmedHome, "miniconda3", "python.exe"),
			filepath.Join(trimmedHome, "anaconda3", "python.exe"),
			filepath.Join(trimmedHome, "miniforge3", "python.exe"),
			filepath.Join(trimmedHome, "mambaforge", "python.exe"),
			filepath.Join(trimmedHome, "scoop", "apps", "python", "current", "python.exe"),
		)
	}
	if programData := strings.TrimSpace(getenv("ProgramData")); programData != "" {
		paths = append(paths,
			filepath.Join(programData, "miniconda3", "python.exe"),
			filepath.Join(programData, "anaconda3", "python.exe"),
			filepath.Join(programData, "miniforge3", "python.exe"),
		)
	}
	return paths
}
