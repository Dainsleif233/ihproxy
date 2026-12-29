package java

import (
	"bytes"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServerRejectsUnusableStatusConfiguration(t *testing.T) {
	var valid bytes.Buffer
	if err := png.Encode(&valid, image.NewRGBA(image.Rect(0, 0, 64, 64))); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		data []byte
		ok   bool
	}{
		{"valid", valid.Bytes(), true},
		{"truncated", valid.Bytes()[:33], false},
		{"oversize", make([]byte, 20*1024+1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "icon.png")
			if err := os.WriteFile(path, tc.data, 0600); err != nil {
				t.Fatal(err)
			}
			cfg := DefaultConfig()
			cfg.Favicon = path
			if err := cfg.Normalize(); err != nil {
				t.Fatal(err)
			}
			_, err := NewServer(cfg)
			if (err == nil) != tc.ok {
				t.Fatalf("accepted=%v, err=%v", tc.ok, err)
			}
		})
	}
	cfg := DefaultConfig()
	cfg.MOTD = strings.Repeat("x", 32767)
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if _, err := NewServer(cfg); err == nil {
		t.Fatal("oversized status JSON accepted")
	}
}

func TestStatusReservesSpaceForPlayerCountGrowth(t *testing.T) {
	cfg := DefaultConfig()
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var packet bytes.Buffer
	if err := srv.sendStatus(&packet); err != nil {
		t.Fatal(err)
	}
	body, err := readPacket(&packet)
	if err != nil {
		t.Fatal(err)
	}
	r := bytes.NewReader(body)
	if _, err := readVarInt(r); err != nil {
		t.Fatal(err)
	}
	jsonText, err := readString(r)
	if err != nil {
		t.Fatal(err)
	}
	// Exactly fill the initial response, which must be rejected because counts grow.
	cfg.MOTD += strings.Repeat("x", 32767-len(jsonText))
	if err := srv.sendStatus(io.Discard); err != nil {
		t.Fatalf("initial status should fit: %v", err)
	}
	if _, err := NewServer(cfg); err == nil {
		t.Fatal("no room reserved for changing player counts")
	}
}
