package client

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestDialPresetCanonicalTrustIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, host, port, config string
		wantHost, wantPort, pin  string
		hash                     bool
	}{
		{"default port", "example.test", "022", "", "example.test", "22", "example.test", false},
		{"mixed case", "EXAMPLE.TEST", "", "", "example.test", "22", "example.test", true},
		{"configured host and port", "fixture", "", "HostName EXAMPLE.TEST\nPort 02222\n", "example.test", "2222", "[example.test]:2222", true},
		{"numeric IPv6", "2001:0DB8::0001", "02222", "", "2001:db8::1", "2222", "[2001:db8::1]:2222", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, preset := range []DialPreset{DialPresetBatchAcceptNew, DialPresetBatchAcceptNewCapturedAgent} {
				dir := t.TempDir()
				trust, cfg := filepath.Join(dir, "known"), filepath.Join(dir, "config")
				config := tc.config
				if tc.hash {
					config += "HashKnownHosts yes\n"
				}
				writePresetFixture(t, cfg, config)
				o, err := Resolve(t.Context(), DialOptions{
					Host: tc.host, Port: tc.port, Preset: preset,
					Sources: Sources{Directory: dir, ConfigFiles: []string{cfg}, KnownHostsFiles: []string{trust},
						AgentSocket: filepath.Join(dir, "fixture-agent")},
				})
				if err != nil {
					t.Fatal(err)
				}
				if o.Host != tc.wantHost || o.Port != tc.wantPort {
					t.Fatalf("target = %q port %q, want %q port %q", o.Host, o.Port, tc.wantHost, tc.wantPort)
				}
				name := tc.pin
				if tc.hash {
					name = knownhosts.HashHostname(name)
				}
				key := trustKey(t).PublicKey()
				pin := name + " " + string(ssh.MarshalAuthorizedKey(key))
				writePresetFixture(t, trust, pin)
				if err := checkTrust(t, o, key); err != nil {
					t.Fatalf("known key rejected: %v", err)
				}
				if err := checkTrust(t, o, trustKey(t).PublicKey()); !errors.Is(err, ErrHostKeyRejected) {
					t.Fatalf("changed key was not refused: %v", err)
				}
				if got, err := os.ReadFile(trust); err != nil || string(got) != pin {
					t.Fatalf("existing pin changed: %v", err)
				}
				requirePresetPathAbsent(t, trust+".lock")

				for _, changed := range []DialOptions{
					{Host: "other.test", Port: o.Port, Preset: o.Preset, Sources: o.Sources, resolved: o.resolved},
					{Host: o.Host, Port: "2022", Preset: o.Preset, Sources: o.Sources, resolved: o.resolved},
				} {
					if _, err := Resolve(t.Context(), changed); err == nil {
						t.Fatal("reused preset accepted a different target")
					}
				}
			}
		})
	}
}

func TestDialPresetRefusesUnrepresentableTrustIdentity(t *testing.T) {
	for _, tc := range []struct{ host, config string }{
		{"example.test,other.test", ""},
		{"K.example.test", ""},
		{"127.1", ""},
		{"0x7f.1", ""},
		{"::ffff:c000:201", ""},
		{"::c000:201", ""},
		{"example.test", "HostName ::not-an-ip\n"},
		{"example.test", "HostKeyAlias Éxample.test\n"},
		{"example.test", "Port 65536\n"},
	} {
		dir := t.TempDir()
		trust, cfg := filepath.Join(dir, "known"), filepath.Join(dir, "config")
		writePresetFixture(t, cfg, tc.config)
		o, err := Resolve(t.Context(), DialOptions{Host: tc.host, Preset: DialPresetBatchAcceptNew,
			Sources: Sources{ConfigFiles: []string{cfg}, KnownHostsFiles: []string{trust}}})
		if err == nil || o.resolved != nil {
			t.Fatalf("unrepresentable identity resolved: %q %q", tc.host, tc.config)
		}
		requirePresetPathAbsent(t, trust)
		requirePresetPathAbsent(t, trust+".lock")
	}
}

func TestDialPresetInheritedAgentIsLiteral(t *testing.T) {
	dir := t.TempDir()
	name := "agent-%p-${fixture}.sock"
	literal := filepath.Join(dir, name)
	sep := string(os.PathSeparator)
	relative := "hop" + sep + ".." + sep + name
	anchored := dir + sep + relative
	config := filepath.Join(dir, "config")
	for _, tc := range []struct{ setting, inherited, want string }{
		{"", literal, literal},
		{"", relative, anchored},
		{"", "none", filepath.Join(dir, "none")},
		{"", "", ""},
		{"IdentityAgent SSH_AUTH_SOCK\n", literal, literal},
		{"IdentityAgent SSH_AUTH_SOCK\n", relative, anchored},
		{"IdentityAgent $SSH_AUTH_SOCK\n", literal, literal},
		{"IdentityAgent $SSH_AUTH_SOCK\n", relative, anchored},
		{"IdentityAgent none\n", literal, ""},
		{"IdentityAgent configured-%p.sock\n", literal, filepath.Join(dir, "configured-2222.sock")},
	} {
		writePresetFixture(t, config, tc.setting)
		o, err := Resolve(t.Context(), DialOptions{Host: "example.test", Port: "02222", Preset: DialPresetBatchAcceptNew,
			Sources: Sources{Directory: dir, ConfigFiles: []string{config}, AgentSocket: tc.inherited}})
		if err != nil || o.Sources.AgentSocket != tc.want {
			t.Fatalf("setting %q with inherited %q got %q, want %q: %v", tc.setting, tc.inherited, o.Sources.AgentSocket, tc.want, err)
		}
	}
}

func TestDialPresetRelativeInheritedAgentDirectory(t *testing.T) {
	o := DialOptions{Host: "example.test", Preset: DialPresetBatchAcceptNew,
		Sources: Sources{AgentSocket: "agent-%p-${fixture}.sock"}}
	for _, directory := range []string{"", "relative-directory"} {
		o.Sources.Directory = directory
		if _, err := Resolve(t.Context(), o); err == nil {
			t.Fatalf("accepted relative inherited socket with directory %q", directory)
		}
	}
	dir := t.TempDir() + string(os.PathSeparator)
	o.Sources.Directory = dir
	got, err := Resolve(t.Context(), o)
	if err != nil || got.Sources.AgentSocket != dir+o.Sources.AgentSocket {
		t.Fatalf("relative socket with trailing directory separator = %q, %v", got.Sources.AgentSocket, err)
	}
}

func requirePresetPathAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected path absent, got %v for %q", err, path)
	}
}
