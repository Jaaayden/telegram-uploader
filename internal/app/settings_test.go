package app

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	tgtransport "github.com/Jaaayden/telegram-uploader/internal/telegram"
)

func TestSettingsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	want := Settings{APIID: 42, ProxyEnabled: true, ProxyAddress: "127.0.0.1:1080", ProxyUsername: "u", LastFolder: "/tmp/videos", ScheduledStartUnix: 1_787_070_600, UploadConcurrency: tgtransport.UploadConcurrencyFast}
	if err := SaveSettings(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("settings = %#v, want %#v", got, want)
	}
	// Windows reports synthesized Unix permission bits; file privacy is
	// governed by ACLs and cannot be asserted through os.FileMode.
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %o", info.Mode().Perm())
		}
	}
}

func TestLoadSettingsDefaultsMissingUploadConcurrency(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"schema_version":1,"settings":{"api_id":42}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.UploadConcurrency != tgtransport.DefaultUploadConcurrency {
		t.Fatalf("upload concurrency = %d, want default %d", got.UploadConcurrency, tgtransport.DefaultUploadConcurrency)
	}
}

func TestSaveSettingsAlwaysPersistsUploadConcurrency(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := SaveSettings(path, Settings{APIID: 42}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := `"upload_concurrency": ` + strconv.Itoa(tgtransport.DefaultUploadConcurrency)
	if !strings.Contains(string(data), want) {
		t.Fatalf("saved settings missing default upload_concurrency: %s", data)
	}
}

func TestMigrateLegacyDataDir(t *testing.T) {
	t.Run("migrates when only legacy exists", func(t *testing.T) {
		parent := t.TempDir()
		legacy := filepath.Join(parent, legacyAppDataDirName)
		next := filepath.Join(parent, appDataDirName)
		if err := os.MkdirAll(legacy, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(legacy, "settings.json"), []byte(`{"ok":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := migrateLegacyDataDir(legacy, next); err != nil {
			t.Fatalf("migrateLegacyDataDir: %v", err)
		}
		if _, err := os.Stat(filepath.Join(next, "settings.json")); err != nil {
			t.Fatalf("expected migrated file in new dir: %v", err)
		}
		if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected legacy dir to be renamed away, stat err=%v", err)
		}
	})

	t.Run("no-op when new already exists", func(t *testing.T) {
		parent := t.TempDir()
		legacy := filepath.Join(parent, legacyAppDataDirName)
		next := filepath.Join(parent, appDataDirName)
		if err := os.MkdirAll(legacy, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(next, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(legacy, "old.txt"), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(next, "new.txt"), []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := migrateLegacyDataDir(legacy, next); err != nil {
			t.Fatalf("migrateLegacyDataDir: %v", err)
		}
		if _, err := os.Stat(filepath.Join(next, "new.txt")); err != nil {
			t.Fatalf("new dir should remain intact: %v", err)
		}
		if _, err := os.Stat(filepath.Join(legacy, "old.txt")); err != nil {
			t.Fatalf("legacy dir should remain untouched: %v", err)
		}
	})

	t.Run("no-op when neither exists", func(t *testing.T) {
		parent := t.TempDir()
		if err := migrateLegacyDataDir(filepath.Join(parent, "legacy"), filepath.Join(parent, "next")); err != nil {
			t.Fatalf("migrateLegacyDataDir: %v", err)
		}
	})

	t.Run("migrates into existing empty destination dir", func(t *testing.T) {
		parent := t.TempDir()
		legacy := filepath.Join(parent, "legacy")
		next := filepath.Join(parent, "next")
		if err := os.MkdirAll(legacy, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(next, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(legacy, "settings.json"), []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := migrateLegacyDataDir(legacy, next); err != nil {
			t.Fatalf("migrateLegacyDataDir: %v", err)
		}
		if _, err := os.Stat(filepath.Join(next, "settings.json")); err != nil {
			t.Fatalf("expected settings.json migrated into empty destination: %v", err)
		}
	})
}
