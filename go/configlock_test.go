package parallelworks

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Every save takes a lock in pw's cache directory, kept out of the home directory of whoever runs the tests.
func TestMain(m *testing.M) {
	cache, err := os.MkdirTemp("", "sdk-cache")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("XDG_CACHE_HOME", cache); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(cache)
	os.Exit(code)
}

// pwCredentialsFile is a credentials file as the pw CLI writes it, with a field of each kind CredentialConfig doesn't model.
const pwCredentialsFile = `{
  "identities": {
    "agent": {
      "token": "pwoa_agent",
      "server": "example.com",
      "name": "agent",
      "canonicalName": "pwc_x@example.com",
      "organization": "org1",
      "workload": {
        "clientId": "pwc_x",
        "subject": "user:alice"
      }
    },
    "work": {
      "token": "pwoa_work",
      "server": "example.com",
      "name": "work",
      "canonicalName": "user:alice@example.com",
      "organization": "org1",
      "oauth": {
        "clientId": "pw-cli",
        "keychainAccount": "work"
      },
      "passkey": {
        "id": "future"
      }
    }
  },
  "currentIdentity": "work",
  "cspBucketCredentials": {
    "aws": {
      "pw://alice/b": {
        "bucketName": "b"
      }
    },
    "azure": null,
    "google": null,
    "oracle": null
  },
  "lastUpdateCheck": {
    "checkedAt": "2026-12-13T00:00:00Z",
    "platformVersion": "8.2.0"
  },
  "telemetry": {
    "optOut": true
  }
}`

func writePWCredentials(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(path, []byte(pwCredentialsFile), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file map[string]any
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestSavingKeepsTheFieldsCredentialConfigDoesNotModel(t *testing.T) {
	upsert := func(cfg *CredentialConfig) error {
		return cfg.UpsertContext("new", "user:bob@example.com", "example.com", "org1", "pwt_new.key")
	}
	saves := map[string]func(t *testing.T, path string){
		"UpdateCredentialConfigAt": func(t *testing.T, path string) {
			if err := UpdateCredentialConfigAt(t.Context(), path, upsert); err != nil {
				t.Fatal(err)
			}
		},
		"Save": func(t *testing.T, path string) {
			cfg, err := LoadCredentialConfigFrom(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := upsert(cfg); err != nil {
				t.Fatal(err)
			}
			if err := cfg.Save(); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, save := range saves {
		t.Run(name, func(t *testing.T) {
			path := writePWCredentials(t)
			want := readJSON(t, path)
			save(t, path)

			got := readJSON(t, path)
			for _, field := range []string{"cspBucketCredentials", "lastUpdateCheck", "telemetry"} {
				if !reflect.DeepEqual(got[field], want[field]) {
					t.Errorf("%s = %v, want %v", field, got[field], want[field])
				}
			}
			gotIdentities, wantIdentities := got["identities"].(map[string]any), want["identities"].(map[string]any)
			for _, name := range []string{"agent", "work"} {
				if !reflect.DeepEqual(gotIdentities[name], wantIdentities[name]) {
					t.Errorf("context %s = %v, want %v", name, gotIdentities[name], wantIdentities[name])
				}
			}
			if gotIdentities["new"] == nil || got["currentIdentity"] != "new" {
				t.Errorf("the upserted context was not saved: %v", got)
			}
		})
	}
}

func TestSavingAnUnchangedConfigRewritesTheFileAsItWas(t *testing.T) {
	path := writePWCredentials(t)
	if err := UpdateCredentialConfigAt(t.Context(), path, func(*CredentialConfig) error { return nil }); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != pwCredentialsFile {
		t.Errorf("file changed:\n%s\nwant:\n%s", data, pwCredentialsFile)
	}
}

func TestSaveToKeepsTheFieldsAnotherWriterChangedSinceTheLoad(t *testing.T) {
	path := writePWCredentials(t)
	cfg, err := LoadCredentialConfigFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	newer := strings.Replace(pwCredentialsFile, `"8.2.0"`, `"8.3.0"`, 1)
	if err := os.WriteFile(path, []byte(newer), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := cfg.SetCurrentContext("agent"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SaveTo(path); err != nil {
		t.Fatal(err)
	}
	got := readJSON(t, path)
	if version := got["lastUpdateCheck"].(map[string]any)["platformVersion"]; version != "8.3.0" {
		t.Errorf("platformVersion = %v, want the 8.3.0 written since the load", version)
	}
	if got["currentIdentity"] != "agent" {
		t.Errorf("currentIdentity = %v, want agent", got["currentIdentity"])
	}
}

func TestSaveToANewFileKeepsTheFieldsTheConfigWasLoadedWith(t *testing.T) {
	cfg, err := LoadCredentialConfigFrom(writePWCredentials(t))
	if err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(t.TempDir(), "credentials")
	if err := cfg.SaveTo(copied); err != nil {
		t.Fatal(err)
	}
	if got := readJSON(t, copied)["telemetry"]; !reflect.DeepEqual(got, map[string]any{"optOut": true}) {
		t.Errorf("telemetry = %v, want it kept", got)
	}
}

// holdCredentialFile runs an update of path that holds the file until the returned func is called.
func holdCredentialFile(t *testing.T, path string) (release func()) {
	t.Helper()
	holding, released := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- UpdateCredentialConfigAt(t.Context(), path, func(cfg *CredentialConfig) error {
			close(holding)
			<-released
			return cfg.UpsertContext("first", "user:alice@example.com", "example.com", "org1", "pwt_first.key")
		})
	}()
	<-holding
	return func() {
		close(released)
		if err := <-done; err != nil {
			t.Errorf("the holding update failed: %v", err)
		}
	}
}

func TestUpdateCredentialConfigWaitsForAnotherUpdate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials")
	release := holdCredentialFile(t, path)

	second := make(chan error, 1)
	go func() {
		second <- UpdateCredentialConfigAt(t.Context(), path, func(cfg *CredentialConfig) error {
			return cfg.UpsertContext("second", "user:bob@example.com", "example.com", "org1", "pwt_second.key")
		})
	}()
	select {
	case err := <-second:
		t.Fatalf("an update ran while another held the file: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	release()
	if err := <-second; err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadCredentialConfigFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Identities["first"]; !ok {
		t.Error("the first update's context was lost")
	}
	if _, ok := cfg.Identities["second"]; !ok {
		t.Error("the second update's context was lost")
	}
}

func TestUpdateCredentialConfigGivesUpWhenItsContextEnds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials")
	release := holdCredentialFile(t, path)
	defer release()

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	err := UpdateCredentialConfigAt(ctx, path, func(*CredentialConfig) error {
		t.Error("mutate ran without the lock")
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want context.DeadlineExceeded", err)
	}
}

func TestUpdateCredentialConfigSavesNothingWhenMutateFails(t *testing.T) {
	path := writePWCredentials(t)
	failed := errors.New("failed")
	err := UpdateCredentialConfigAt(t.Context(), path, func(cfg *CredentialConfig) error {
		cfg.CurrentIdentity = "agent"
		return failed
	})
	if !errors.Is(err, failed) {
		t.Fatalf("err = %v, want mutate's", err)
	}
	if data, _ := os.ReadFile(path); string(data) != pwCredentialsFile {
		t.Errorf("file changed:\n%s", data)
	}
}

func TestCredentialConfigLockPathIsPWs(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	got, err := CredentialConfigLockPath("/home/alice/.config/pw/credentials")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(cache, "pw", "credentials-217b7ad439cc2310.lock"); got != want {
		t.Errorf("lock path = %q, want %q", got, want)
	}

	t.Setenv("XDG_CACHE_HOME", "relative")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := CredentialConfigLockPath("/home/alice/.config/pw/credentials"); err != nil || filepath.Dir(got) != filepath.Join(home, ".cache", "pw") {
		t.Errorf("lock path = %q, %v; want it in ~/.cache/pw when XDG_CACHE_HOME is not absolute", got, err)
	}
}
