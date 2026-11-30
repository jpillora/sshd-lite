package client

import (
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestDialPresetDefaultTrustContinuity(t *testing.T) {
	dir := t.TempDir()
	primary := filepath.Join(dir, ".ssh", "known_hosts")
	secondary := primary + "2"
	options := DialOptions{Host: "example.test", User: "git", Sources: Sources{Home: dir, Directory: dir}}
	for _, preset := range []DialPreset{DialPresetDefault, DialPresetBatchAcceptNew, DialPresetBatchAcceptNewCapturedAgent} {
		input := options
		input.Preset = preset
		if preset == DialPresetBatchAcceptNewCapturedAgent {
			input.Sources.AgentSocket = filepath.Join(dir, "agent")
		}
		o, err := Resolve(t.Context(), input)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{primary}
		if preset != DialPresetDefault {
			want = append(want, secondary)
		}
		if runtime.GOOS != "windows" {
			want = append(want, "/etc/ssh/ssh_known_hosts")
			if preset != DialPresetDefault {
				want = append(want, "/etc/ssh/ssh_known_hosts2")
			}
		}
		if !reflect.DeepEqual(o.resolved.known, want) || o.resolved.writeTrust != primary {
			t.Fatalf("preset %d uses trust %q and writes %q, want %q and %q", preset, o.resolved.known, o.resolved.writeTrust, want, primary)
		}
	}

	options.Preset = DialPresetBatchAcceptNew
	config := filepath.Join(dir, "config")
	writePresetFixture(t, config, "GlobalKnownHostsFile none\n")
	options.Sources.ConfigFiles = []string{config}
	o, err := Resolve(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(o.resolved.known, []string{primary, secondary}) {
		t.Fatalf("explicit global policy selected %q", o.resolved.known)
	}
	key := trustKey(t).PublicKey()
	pin := knownhosts.Line([]string{"example.test"}, key) + "\n"
	if err := os.Mkdir(filepath.Dir(secondary), 0700); err != nil {
		t.Fatal(err)
	}
	writePresetFixture(t, secondary, pin)
	if err := checkTrust(t, o, key); err != nil {
		t.Fatalf("key in secondary default file rejected: %v", err)
	}
	if err := checkTrust(t, o, trustKey(t).PublicKey()); !errors.Is(err, ErrHostKeyRejected) {
		t.Fatalf("replaced key in secondary default file: %v", err)
	}
	if got, err := os.ReadFile(secondary); err != nil || string(got) != pin {
		t.Fatalf("secondary pin changed: %v", err)
	}
	for _, path := range []string{primary, primary + ".lock"} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("trust check created %s: %v", path, err)
		}
	}

	explicit := filepath.Join(dir, "explicit")
	options.Sources.KnownHostsFiles = []string{explicit}
	o, err = Resolve(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(o.resolved.known, []string{explicit}) || o.resolved.writeTrust != explicit {
		t.Fatalf("explicit authority selected %q and writes %q", o.resolved.known, o.resolved.writeTrust)
	}
}

func TestDialPresetLiteralHostKeyAlias(t *testing.T) {
	for _, tc := range []struct {
		name, alias string
		hashed      bool
	}{
		{"unqualified", "pin.example", false},
		{"literal colon", "pin.example:2044", false},
		{"literal bracketed", "[pin.example]:2044", false},
		{"literal brackets", "[PIN.example]", false},
		{"hashed literal percent", "PIN.example-%p:2044", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, path := dialPresetAliasOptions(t, tc.alias, tc.hashed)
			key, wrong := trustKey(t).PublicKey(), trustKey(t).PublicKey()
			name := strings.ToLower(tc.alias)
			if tc.hashed {
				name = knownhosts.HashHostname(name)
			}
			pin := name + " " + string(ssh.MarshalAuthorizedKey(key))
			writePresetFixture(t, path, pin)
			if err := checkTrust(t, o, key); err != nil {
				t.Fatalf("existing literal alias rejected: %v", err)
			}
			if err := checkTrust(t, o, wrong); !errors.Is(err, ErrHostKeyRejected) {
				t.Fatalf("changed alias key: %v", err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != pin {
				t.Fatalf("learned another key despite the alias pin: %v", err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}

			if err := checkTrust(t, o, key); err != nil {
				t.Fatalf("first contact: %v", err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.hashed && string(got) != pin {
				t.Fatalf("wrote wrong alias token: %q", got)
			}
			if tc.hashed && !strings.HasPrefix(string(got), "|1|") {
				t.Fatalf("wrote unhashed alias: %q", got)
			}
			if err := checkTrust(t, o, key); err != nil {
				t.Fatalf("first-contact entry cannot be read back: %v", err)
			}
			if err := checkTrust(t, o, wrong); !errors.Is(err, ErrHostKeyRejected) {
				t.Fatalf("changed first-contact key: %v", err)
			}
			if after, err := os.ReadFile(path); err != nil || string(after) != string(got) {
				t.Fatalf("alias continuity changed trust: %v", err)
			}
		})
	}
}

func TestDialPresetLiteralAliasLockedRecheck(t *testing.T) {
	const alias = "pin.example:2044"
	o, path := dialPresetAliasOptions(t, alias, false)
	check, err := prepareTrust(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	pin := alias + " " + string(ssh.MarshalAuthorizedKey(trustKey(t).PublicKey()))
	writePresetFixture(t, path, pin)
	err = check("ignored", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2222}, trustKey(t).PublicKey())
	var writeErr *TrustWriteError
	if !errors.As(err, &writeErr) || writeErr.Published || !errors.Is(err, ErrHostKeyRejected) {
		t.Fatalf("locked recheck accepted a changed key: %v", err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != pin {
		t.Fatalf("locked recheck changed trust: %v", err)
	}
	if _, err := os.Lstat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owned lock remains: %v", err)
	}
}

func TestDialPresetLiteralAliasCertificate(t *testing.T) {
	const alias = "[pin.example]:2044"
	o, path := dialPresetAliasOptions(t, alias, false)
	ca := trustKey(t)
	writePresetFixture(t, path, "@cert-authority "+alias+" "+string(ssh.MarshalAuthorizedKey(ca.PublicKey())))
	for _, principal := range []string{alias, "pin.example"} {
		cert := &ssh.Certificate{Key: trustKey(t).PublicKey(), CertType: ssh.HostCert,
			ValidPrincipals: []string{principal}, ValidBefore: ssh.CertTimeInfinity}
		if err := cert.SignCert(rand.Reader, ca); err != nil {
			t.Fatal(err)
		}
		err := checkTrust(t, o, cert)
		if principal == alias && err != nil || principal != alias && !errors.Is(err, ErrHostKeyRejected) {
			t.Fatalf("host certificate with principal %q: %v", principal, err)
		}
	}
}

func TestDialPresetCapturedAgentSocketBinding(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "literal-%p.sock")
	o, err := Resolve(t.Context(), DialOptions{Host: "example.test", Preset: DialPresetBatchAcceptNewCapturedAgent,
		Sources: Sources{AgentSocket: socket}})
	if err != nil {
		t.Fatal(err)
	}
	if same, err := Resolve(t.Context(), o); err != nil || same.Sources.AgentSocket != socket {
		t.Fatalf("resolved socket did not remain literal: %v", err)
	}
	for _, socket := range []string{"", "relative.sock", filepath.Join(dir, "other.sock")} {
		changed := o
		changed.Sources.AgentSocket = socket
		if _, err := Resolve(t.Context(), changed); err == nil {
			t.Fatalf("allowed changed captured socket %q", socket)
		}
	}
}

func TestDialPresetLiteralAliasRefusesNonLiteralToken(t *testing.T) {
	for _, alias := range []string{"", "two words", "one,two", "*", "@marker"} {
		t.Run(alias, func(t *testing.T) {
			config := filepath.Join(t.TempDir(), "config")
			writePresetFixture(t, config, "HostKeyAlias \""+alias+"\"\n")
			_, err := Resolve(t.Context(), DialOptions{Host: "example.test", Preset: DialPresetBatchAcceptNew,
				Sources: Sources{ConfigFiles: []string{config}}})
			if err == nil || !strings.Contains(err.Error(), "invalid HostKeyAlias") {
				t.Fatalf("nonliteral alias %q: %v", alias, err)
			}
		})
	}
}

func dialPresetAliasOptions(t *testing.T, alias string, hashed bool) (DialOptions, string) {
	t.Helper()
	dir := t.TempDir()
	path, config := filepath.Join(dir, "known"), filepath.Join(dir, "config")
	text := "HostKeyAlias " + alias + "\n"
	if hashed {
		text += "HashKnownHosts yes\n"
	}
	writePresetFixture(t, config, text)
	o, err := Resolve(t.Context(), DialOptions{Host: "example.test", User: "git", Port: "2222",
		Preset: DialPresetBatchAcceptNew, Sources: Sources{ConfigFiles: []string{config}, KnownHostsFiles: []string{path}}})
	if err != nil {
		t.Fatal(err)
	}
	return o, path
}

func writePresetFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}
