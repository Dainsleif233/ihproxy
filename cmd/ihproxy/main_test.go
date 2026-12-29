package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func exitCode(err error) int {
	var ee *exitError
	if errors.As(err, &ee) {
		return ee.code
	}
	if err != nil {
		return 1
	}
	return 0
}

func TestCheckExample(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"check", "--config", "../../configs/example.toml"}, &out, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "configuration OK (java, bedrock)") {
		t.Fatalf("output %q", out.String())
	}
}

func TestSubcommandChecks(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"java", "-b", "play.example.net:25565", "-H", "play.example.net", "--check"}, &out, &out); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"bedrock", "--backend=play.example.net:19132", "-a", "203.0.113.1", "--advertise", "2001:db8::1", "-Tt"}, &out, &out); err != nil {
		t.Fatal(err)
	}
	// Bedrock has no usable defaults for backend and advertise.
	if err := run([]string{"bedrock", "-t"}, &out, &out); exitCode(err) != 2 {
		t.Fatalf("bedrock without backend: %v", err)
	}
	if err := run([]string{"bedrock", "-b", "a:1", "-a", "no_pe", "-t"}, &out, &out); exitCode(err) != 2 {
		t.Fatalf("bad advertise: %v", err)
	}
}

func TestUsageErrors(t *testing.T) {
	var out bytes.Buffer
	for _, args := range [][]string{
		nil,
		{"frobnicate"},
		{"run"},
		{"check"},
		{"java", "--nope"},
		{"java", "-backend", "a:1"}, // a single dash takes short flags only
		{"java", "extra"},
	} {
		if err := run(args, &out, &out); exitCode(err) != 2 {
			t.Fatalf("%v: %v", args, err)
		}
	}
	for _, args := range [][]string{{"version"}, {"-V"}, {"--version"}} {
		if err := run(args, &out, &out); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
}

func TestRunRejectsEmptyConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.toml")
	if err := os.WriteFile(path, []byte("debug = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run([]string{"run", "-c", path}, &out, &out); exitCode(err) != 2 {
		t.Fatalf("empty config: %v", err)
	}
}
