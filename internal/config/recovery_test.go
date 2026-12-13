package config

import (
	"os"
	"testing"
)

func TestUnreadableSettingsCannotBeOverwritten(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	path := SettingsPath()
	const broken = "{"
	if err := os.WriteFile(path, []byte(broken), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Load()
	if err == nil || Save(s) == nil {
		t.Fatal("expected blocked save")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != broken {
		t.Fatal(string(data), err)
	}
}
