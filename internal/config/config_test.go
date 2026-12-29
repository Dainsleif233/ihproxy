package config

import (
	"strings"
	"testing"
)

func TestExampleIsValid(t *testing.T) {
	f, err := Load("../../configs/example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if f.Java == nil || f.Bedrock == nil {
		t.Fatalf("example should configure both proxies: %+v", f)
	}
	if err := f.Java.Normalize(); err != nil {
		t.Fatalf("java: %v", err)
	}
	if err := f.Bedrock.Normalize(); err != nil {
		t.Fatalf("bedrock: %v", err)
	}
}

func TestSectionsAreOptionalAndDefaulted(t *testing.T) {
	f, err := Parse([]byte("debug = true\n\n[java]\nbackend = \"play.example.net:25565\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if f.Bedrock != nil {
		t.Fatal("absent bedrock section was created")
	}
	if f.Java == nil || f.Java.Backend != "play.example.net:25565" || f.Java.Listen != ":25565" || !f.Java.Debug {
		t.Fatalf("java section not decoded over defaults: %+v", f.Java)
	}

	f, err = Parse([]byte("[bedrock]\n"), "test")
	if err != nil || f.Bedrock == nil || f.Bedrock.Listen != ":19132" || f.Java != nil {
		t.Fatalf("empty bedrock table: %+v %v", f, err)
	}
}

func TestUnknownKeysAreRejected(t *testing.T) {
	for _, data := range []string{
		"unknown = 1\n",
		"[java]\nunknown_option = true\n",
		"[bedrock]\nlisten = \":19132\"\ntypo = 1\n",
		"[mystery]\n",
		"java = 1\n",
		"[java]\ndebug = true\n",
	} {
		if _, err := Parse([]byte(data), "test"); err == nil {
			t.Fatalf("accepted %q", data)
		}
	}
	_, err := Parse([]byte("[java]\nunknown_option = true\n"), "test")
	if err == nil || !strings.Contains(err.Error(), "java.unknown_option") {
		t.Fatalf("error does not name the key: %v", err)
	}
}
