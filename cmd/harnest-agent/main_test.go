// Tests native launcher flag parsing, including the parent-stdin watchdog option.
package main

import (
	"reflect"
	"testing"
)

// TestParseOptionsWatchStdinFlag verifies CLI flag parsing and argument stripping.
func TestParseOptionsWatchStdinFlag(t *testing.T) {
	t.Setenv("HARNEST_AGENT_RUNTIME", "")
	t.Setenv("HARNEST_WATCH_STDIN", "")

	opts, err := parseOptions([]string{"--watch-stdin", "serve", "--port", "8080"})
	if err != nil {
		t.Fatalf("parseOptions failed: %v", err)
	}
	if !opts.watchStdin || !reflect.DeepEqual(opts.args, []string{"serve", "--port", "8080"}) {
		t.Fatalf("unexpected options: %+v", opts)
	}

	combined, err := parseOptions([]string{"--runtime", "/rt", "--watch-stdin", "--server-config=/srv.yaml", "run"})
	if err != nil {
		t.Fatalf("combined flags failed: %v", err)
	}
	if combined.runtime != "/rt" || combined.server != "/srv.yaml" || !combined.watchStdin {
		t.Fatalf("unexpected combined options: %+v", combined)
	}
	if !reflect.DeepEqual(combined.args, []string{"run"}) {
		t.Fatalf("unexpected forwarded args: %v", combined.args)
	}
}

// TestParseOptionsWatchStdinEnvAndErrors verifies env opt-in, false override, and invalid values.
func TestParseOptionsWatchStdinEnvAndErrors(t *testing.T) {
	t.Setenv("HARNEST_AGENT_RUNTIME", "")
	t.Setenv("HARNEST_WATCH_STDIN", "1")

	envOpts, err := parseOptions([]string{"serve"})
	if err != nil || !envOpts.watchStdin {
		t.Fatalf("env opt-in failed: %+v, err=%v", envOpts, err)
	}
	disabledOpts, err := parseOptions([]string{"--watch-stdin=false", "serve"})
	if err != nil || disabledOpts.watchStdin {
		t.Fatalf("explicit false override failed: %+v, err=%v", disabledOpts, err)
	}
	if _, err = parseOptions([]string{"--watch-stdin=maybe", "serve"}); err == nil {
		t.Fatal("invalid boolean value for --watch-stdin was accepted")
	}
}

// TestParseNativeServeAndRunFlags verifies help handling, -- separator, and extra positional rejection.
func TestParseNativeServeAndRunFlags(t *testing.T) {
	serveCfg, err := parseNativeServeFlags([]string{"--help"})
	if err != nil || !serveCfg.help {
		t.Fatalf("expected serve --help flag, got (%+v, %v)", serveCfg, err)
	}
	runCfg, err := parseNativeRunFlags([]string{"--session", "s1", "--", "-literal-message"})
	if err != nil || runCfg.session != "s1" || runCfg.message != "-literal-message" {
		t.Fatalf("unexpected run flags after --: (%+v, %v)", runCfg, err)
	}
	if _, err := parseNativeRunFlags([]string{"first", "second"}); err == nil {
		t.Fatal("expected extra positional argument in run to fail")
	}
}
