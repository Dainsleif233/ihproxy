// Package config loads the ihproxy TOML file: global options plus one
// optional section per proxy.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/Dainsleif233/ihproxy/internal/bedrock"
	"github.com/Dainsleif233/ihproxy/internal/java"
)

// File is the whole configuration file.
//
//	debug = false
//	log_connections = false
//
//	[java]
//	...
//
//	[bedrock]
//	...
//
// A proxy runs under `ihproxy run` only when its section is present.
type File struct {
	Debug          bool            `toml:"debug"`
	LogConnections bool            `toml:"log_connections"`
	Java           *java.Config    `toml:"java"`
	Bedrock        *bedrock.Config `toml:"bedrock"`
}

// Default returns a configuration with both sections at their defaults and
// neither marked present.
func Default() *File {
	return &File{}
}

// Load reads path. Sections that appear in the file are decoded over their
// defaults; absent sections stay nil. Unknown keys are an error.
func Load(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(data, path)
}

// Parse decodes TOML data; name is used in error messages.
func Parse(data []byte, name string) (*File, error) {
	var present map[string]any
	if err := toml.Unmarshal(data, &present); err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	f := &File{}
	for _, key := range []string{"java", "bedrock"} {
		v, ok := present[key]
		if !ok {
			continue
		}
		if _, table := v.(map[string]any); !table {
			return nil, fmt.Errorf("parse %s: %s must be a table", name, key)
		}
		if key == "java" {
			f.Java = java.DefaultConfig()
		} else {
			f.Bedrock = bedrock.DefaultConfig()
		}
	}

	decoder := toml.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(f); err != nil {
		var missing *toml.StrictMissingError
		if errors.As(err, &missing) {
			keys := make([]string, 0, len(missing.Errors))
			for _, field := range missing.Errors {
				line, col := field.Position()
				keys = append(keys, fmt.Sprintf("%s (%d:%d)", strings.Join(field.Key(), "."), line, col))
			}
			return nil, fmt.Errorf("parse %s: unknown fields %s: %w", name, strings.Join(keys, ", "), err)
		}
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	f.apply()
	return f, nil
}

// apply copies the global options into the present sections.
func (f *File) apply() {
	if f.Java != nil {
		f.Java.Debug = f.Debug
		f.Java.LogConnections = f.LogConnections
	}
	if f.Bedrock != nil {
		f.Bedrock.Debug = f.Debug
		f.Bedrock.LogConnections = f.LogConnections
	}
}

// SetDebug turns on debug logging globally and in every present section.
func (f *File) SetDebug() {
	f.Debug = true
	f.apply()
}
