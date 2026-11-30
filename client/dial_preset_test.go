package client

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestDialPresetResolvePrecedence(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	text := "Host alias\n HostName example.test\n User git\n Port 2222\n" +
		" IdentityAgent configured.sock\n IdentitiesOnly yes\n IdentityFile listed-key\n" +
		" BatchMode no\n StrictHostKeyChecking yes\n UserKnownHostsFile known\n SendEnv NO_COLOR\n"
	if err := os.WriteFile(config, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	configured := filepath.Join(dir, "configured.sock")
	captured := filepath.Join(dir, "captured-%p.sock")
	for _, tc := range []struct {
		name   string
		preset DialPreset
		agent  string
		only   bool
		batch  bool
		strict string
	}{
		{"default", DialPresetDefault, configured, true, false, "yes"},
		{"batch", DialPresetBatchAcceptNew, configured, true, true, "accept-new"},
		{"captured agent", DialPresetBatchAcceptNewCapturedAgent, captured, false, true, "accept-new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, err := Resolve(t.Context(), DialOptions{Host: "alias", Preset: tc.preset, Sources: Sources{
				Directory: dir, ConfigFiles: []string{config}, AgentSocket: captured,
				Environment: map[string]string{"NO_COLOR": "1", "UNLISTED": "ignored"},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if o.Sources.AgentSocket != tc.agent || o.resolved.only != tc.only ||
				o.resolved.batch != tc.batch || o.resolved.strict != tc.strict {
				t.Fatalf("agent=%q only=%t batch=%t strict=%q", o.Sources.AgentSocket, o.resolved.only, o.resolved.batch, o.resolved.strict)
			}
			if o.Host != "example.test" || o.User != "git" || o.Port != "2222" ||
				o.resolved.writeTrust != filepath.Join(dir, "known") ||
				!reflect.DeepEqual(o.IdentityFiles, []string{filepath.Join(dir, "listed-key")}) ||
				!reflect.DeepEqual(o.SendEnvironment, []EnvironmentEntry{{"NO_COLOR", "1"}}) {
				t.Fatal("preset changed other resolved SSH policy")
			}
			if tc.batch {
				o.Interaction.Passphrase = func(context.Context, string) ([]byte, error) {
					t.Fatal("batch attempted a passphrase prompt")
					return nil, nil
				}
				if _, err := decryptIdentity(t.Context(), o, "selected-key", nil); !errors.Is(err, ErrInteractionRequired) {
					t.Fatalf("batch encrypted identity: %v", err)
				}
			}
		})
	}
}

func TestDialPresetResolveRefusals(t *testing.T) {
	for _, tc := range []struct {
		config    string
		preset    DialPreset
		directive string
	}{
		{"StrictHostKeyChecking accept-new\n", DialPresetDefault, "stricthostkeychecking"},
		{"ProxyJump gateway\n", DialPresetBatchAcceptNew, "proxyjump"},
	} {
		p := filepath.Join(t.TempDir(), "config")
		if err := os.WriteFile(p, []byte(tc.config), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := Resolve(t.Context(), DialOptions{Host: "example.test", Preset: tc.preset, Sources: Sources{ConfigFiles: []string{p}}})
		var unsupported *UnsupportedError
		if !errors.As(err, &unsupported) || unsupported.Directive != tc.directive {
			t.Fatalf("wanted unsupported %s, got %v", tc.directive, err)
		}
	}
	for _, o := range []DialOptions{
		{Host: "example.test", Preset: DialPreset(255)},
		{Host: "example.test", Preset: DialPresetBatchAcceptNewCapturedAgent},
		{Host: "example.test", Preset: DialPresetBatchAcceptNewCapturedAgent, Sources: Sources{AgentSocket: "relative.sock"}},
		{Host: "example.test", Preset: DialPresetBatchAcceptNew, Auth: []ssh.AuthMethod{}},
	} {
		if _, err := Resolve(t.Context(), o); err == nil {
			t.Fatalf("unsupported preset input accepted: %d", o.Preset)
		}
	}
	o, err := Resolve(t.Context(), DialOptions{Host: "example.test", Preset: DialPresetBatchAcceptNew})
	if err != nil {
		t.Fatal(err)
	}
	o.Preset = DialPresetDefault
	if _, err := Resolve(t.Context(), o); err == nil {
		t.Fatal("resolved preset was allowed to change")
	}
}

func dialPresetTrustOptions(t *testing.T, path string) DialOptions {
	t.Helper()
	o, err := Resolve(t.Context(), DialOptions{
		Host: "example.test", User: "git", Preset: DialPresetBatchAcceptNew,
		Sources: Sources{KnownHostsFiles: []string{path}},
		Interaction: Interaction{ConfirmHost: func(context.Context, HostKey) (bool, error) {
			t.Fatal("preset attempted a host prompt")
			return false, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestDialPresetTrustWritesOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known")
	key, other := trustKey(t).PublicKey(), trustKey(t).PublicKey()
	unrelated := knownhosts.Line([]string{"other.test"}, other) + "\n"
	if err := os.WriteFile(path, []byte(unrelated), 0640); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	o := dialPresetTrustOptions(t, path)
	if err := checkTrust(t, o, key); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Mode().Perm() != before.Mode().Perm() || runtime.GOOS != "windows" && os.SameFile(before, after) {
		t.Fatal("first contact did not atomically replace the file with its original permissions")
	}
	if err := checkTrust(t, o, key); err != nil {
		t.Fatal(err)
	}
	if err := checkTrust(t, o, other); !errors.Is(err, ErrHostKeyRejected) {
		t.Fatalf("changed key: %v", err)
	}
	raw, err := os.ReadFile(path)
	if want := unrelated + knownhosts.Line([]string{"example.test"}, key) + "\n"; err != nil || string(raw) != want {
		t.Fatalf("known hosts did not retain one new entry: %v", err)
	}
	repeated, err := os.Stat(path)
	if err != nil || runtime.GOOS != "windows" && !os.SameFile(after, repeated) {
		t.Fatalf("matching or changed key rewrote trust: %v", err)
	}
	if _, err := os.Lstat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("trust lock remains: %v", err)
	}
}

func TestDialPresetTrustRefusals(t *testing.T) {
	key := trustKey(t).PublicKey()
	t.Run("untrusted certificate", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "known")
		cert := &ssh.Certificate{Key: key, CertType: ssh.HostCert, ValidPrincipals: []string{"example.test"}, ValidBefore: ssh.CertTimeInfinity}
		if err := cert.SignCert(rand.Reader, trustKey(t)); err != nil {
			t.Fatal(err)
		}
		if err := checkTrust(t, dialPresetTrustOptions(t, path), cert); !errors.Is(err, ErrHostKeyRejected) {
			t.Fatalf("certificate refusal: %v", err)
		}
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("certificate was enrolled: %v", err)
		}
	})
	t.Run("revoked after snapshot", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "known")
		o := dialPresetTrustOptions(t, path)
		check, err := prepareTrust(t.Context(), o)
		if err != nil {
			t.Fatal(err)
		}
		revoked := "@revoked " + knownhosts.Line([]string{"example.test"}, key) + "\n"
		if err := os.WriteFile(path, []byte(revoked), 0600); err != nil {
			t.Fatal(err)
		}
		if err := check("ignored", &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 22}, key); !errors.Is(err, ErrHostKeyRejected) {
			t.Fatalf("locked revocation recheck: %v", err)
		}
		if err := checkTrust(t, o, key); !errors.Is(err, ErrHostKeyRejected) {
			t.Fatalf("preexisting revocation: %v", err)
		}
		raw, err := os.ReadFile(path)
		if err != nil || string(raw) != revoked {
			t.Fatalf("revoked trust changed: %v", err)
		}
		if _, err := os.Lstat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("trust lock remains: %v", err)
		}
	})
	t.Run("canceled first contact", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "known")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		check, err := prepareTrust(ctx, dialPresetTrustOptions(t, path))
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		if err := check("ignored", &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 22}, key); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled first contact: %v", err)
		}
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("canceled first contact published trust: %v", err)
		}
	})
	t.Run("foreign lock", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "known")
		lock := path + ".lock"
		if err := os.WriteFile(lock, []byte("foreign"), 0600); err != nil {
			t.Fatal(err)
		}
		err := checkTrust(t, dialPresetTrustOptions(t, path), key)
		var writeErr *TrustWriteError
		if !errors.As(err, &writeErr) || writeErr.Published {
			t.Fatalf("lock refusal: %v", err)
		}
		raw, err := os.ReadFile(lock)
		if err != nil || string(raw) != "foreign" {
			t.Fatalf("foreign lock changed: %v", err)
		}
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("trust published under a foreign lock: %v", err)
		}
	})
}
