// Package config stores the API key between runs.
//
// Under `adb shell` HOME is "/" (not writable) and the only shell-owned place is /data/local/tmp; under Termux HOME is
// the app's own home. So the file goes to the first writable of $TDBG_HOME, $XDG_CONFIG_HOME/tdbg,
// $HOME/.config/tdbg, /data/local/tmp/.tdbg. It is written 0600 in a 0700 directory.
package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// Config is what is kept between runs.
type Config struct {
	Key     string `json:"key,omitempty"`
	Package string `json:"package,omitempty"`
	Port    int    `json:"port,omitempty"`
}

// Dirs is the search order for the config directory.
func Dirs() []string {
	var dirs []string
	if d := os.Getenv("TDBG_HOME"); d != "" {
		dirs = append(dirs, d)
	}
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		dirs = append(dirs, filepath.Join(d, "tdbg"))
	}
	if h := os.Getenv("HOME"); h != "" && h != "/" {
		dirs = append(dirs, filepath.Join(h, ".config", "tdbg"))
	}
	dirs = append(dirs, "/data/local/tmp/.tdbg")
	return dirs
}

// Path is the file a saved config is read from: the first directory in Dirs that holds one, else where Save would
// write.
func Path() string {
	for _, d := range Dirs() {
		p := filepath.Join(d, "config.json")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	for _, d := range Dirs() {
		if writable(d) {
			return filepath.Join(d, "config.json")
		}
	}
	return filepath.Join(Dirs()[0], "config.json")
}

func writable(dir string) bool {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false
	}
	f, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return false
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	return true
}

// Load reads the saved config; a missing file is an empty config.
func Load() (Config, string, error) {
	p := Path()
	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return Config{}, p, nil
	}
	if err != nil {
		return Config{}, p, err
	}
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return Config{}, p, err
	}
	return c, p, nil
}

// Save writes c, 0600.
func Save(c Config) (string, error) {
	p := Path()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return p, err
	}
	raw, _ := json.MarshalIndent(c, "", "  ")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return p, err
	}
	return p, os.Rename(tmp, p)
}
