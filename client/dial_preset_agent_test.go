//go:build !windows

package client

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestDialPresetAgentWithUnrelatedEncryptedIdentity(t *testing.T) {
	dir := t.TempDir()
	encrypted := filepath.Join(dir, "locked")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	// Legacy PEM has no unencrypted public key. There is no .pub sidecar.
	block, err := x509.EncryptPEMBlock(rand.Reader, "EC PRIVATE KEY", der, []byte("fixture only"), x509.PEMCipherAES256)
	if err != nil {
		t.Fatal(err)
	}
	encoded := pem.EncodeToMemory(block)
	var missing *ssh.PassphraseMissingError
	if _, err := ssh.ParsePrivateKey(encoded); !errors.As(err, &missing) || missing.PublicKey != nil {
		t.Fatalf("fixture does not hide the public key: %v", err)
	}
	writePresetFixture(t, encrypted, string(encoded))
	config := filepath.Join(dir, "config")
	writePresetFixture(t, config, "IdentityAgent none\nIdentitiesOnly yes\n")
	clientKey, signer := keyForTest(t)
	_, hostKey := keyForTest(t)

	for _, tc := range []struct {
		name     string
		preset   DialPreset
		agent    bool
		relative bool
	}{
		{"captured agent", DialPresetBatchAcceptNewCapturedAgent, true, false},
		{"inherited literal agent", DialPresetBatchAcceptNew, true, false},
		{"relative inherited agent", DialPresetBatchAcceptNew, true, true},
		{"no eligible signer", DialPresetBatchAcceptNew, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			peer, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			var offered atomic.Bool
			serverConfig := &ssh.ServerConfig{PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
				if conn.User() != "git" || !bytes.Equal(key.Marshal(), signer.PublicKey().Marshal()) {
					return nil, errors.New("unexpected identity")
				}
				offered.Store(true)
				return nil, nil
			}}
			serverConfig.AddHostKey(hostKey)
			peerResult := servePresetFixture(t, ctx, peer, func(conn net.Conn) error {
				s, _, _, err := ssh.NewServerConn(conn, serverConfig)
				if err != nil {
					return err
				}
				defer s.Close()
				_ = s.Wait()
				return nil
			})
			host, port, err := net.SplitHostPort(peer.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			known := filepath.Join(t.TempDir(), "known")
			writePresetFixture(t, known, knownhosts.Line([]string{peer.Addr().String()}, hostKey.PublicKey())+"\n")
			o := DialOptions{Host: host, Port: port, User: "git", Preset: tc.preset,
				Sources:       Sources{ConfigFiles: []string{config}, KnownHostsFiles: []string{known}},
				IdentityFiles: []string{encrypted}}
			var prompted atomic.Bool
			o.Interaction.Passphrase = func(context.Context, string) ([]byte, error) {
				prompted.Store(true)
				return nil, errors.New("unexpected passphrase prompt")
			}
			var agentResult <-chan error
			if tc.agent {
				ring := agent.NewKeyring()
				if err := ring.Add(agent.AddedKey{PrivateKey: clientKey}); err != nil {
					t.Fatal(err)
				}
				var socket string
				if tc.relative {
					o.Sources.Directory, o.Sources.AgentSocket, socket = relativePresetAgentSocket(t, ctx)
				} else {
					socket = agentSocketForTest(t)
					if tc.preset == DialPresetBatchAcceptNew {
						socket += "-%p"
					}
					o.Sources.AgentSocket = socket
				}
				if tc.preset == DialPresetBatchAcceptNew {
					o.Sources.ConfigFiles = nil
				}
				listener, err := net.Listen("unix", socket)
				if err != nil {
					t.Fatal(err)
				}
				agentResult = servePresetFixture(t, ctx, listener, func(conn net.Conn) error {
					return agent.ServeAgent(ring, conn)
				})
			}
			c, err := Dial(ctx, o)
			if c != nil {
				_ = c.Close()
			}
			if prompted.Load() {
				t.Fatal("batch attempted to prompt for the unrelated identity")
			}
			if tc.agent {
				if err != nil || c == nil || !offered.Load() {
					t.Fatalf("selected agent could not authenticate: %v", err)
				}
				select {
				case e := <-agentResult:
					if e != nil && !errors.Is(e, io.EOF) {
						t.Fatalf("agent did not close cleanly: %v", e)
					}
				case <-ctx.Done():
					t.Fatal("agent remained open after Dial")
				}
			} else if c != nil || offered.Load() || !errors.Is(err, ErrInteractionRequired) {
				t.Fatalf("file-only batch path changed its refusal: %v", err)
			}
			select {
			case e := <-peerResult:
				if (e == nil) != tc.agent {
					t.Fatalf("peer authentication result: %v", e)
				}
			case <-ctx.Done():
				t.Fatal("SSH peer did not close after Dial")
			}
		})
	}
}

func relativePresetAgentSocket(t *testing.T, ctx context.Context) (directory, inherited, socket string) {
	t.Helper()
	root := filepath.Dir(agentSocketForTest(t))
	directory, cwd := filepath.Join(root, "invocation"), filepath.Join(root, "cwd")
	target := filepath.Join(root, "target")
	for _, path := range []string{directory, filepath.Join(cwd, "hop"), filepath.Join(target, "child")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../target/child", filepath.Join(directory, "hop")); err != nil {
		t.Fatal(err)
	}
	const name = "agent-%p-${fixture}.sock"
	// Both an unanchored socket and a lexically cleaned path lead to
	// existing agents without the peer's admitted key.
	for _, decoy := range []string{filepath.Join(cwd, name), filepath.Join(directory, name)} {
		listener, err := net.Listen("unix", decoy)
		if err != nil {
			t.Fatal(err)
		}
		servePresetFixture(t, ctx, listener, func(conn net.Conn) error {
			return agent.ServeAgent(agent.NewKeyring(), conn)
		})
	}
	t.Chdir(cwd)
	return directory, "hop/../" + name, filepath.Join(target, name)
}

func servePresetFixture(t *testing.T, ctx context.Context, listener net.Listener, serve func(net.Conn) error) <-chan error {
	t.Helper()
	result, done := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			result <- err
			return
		}
		defer conn.Close()
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer stop()
		result <- serve(conn)
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("fixture did not retire")
		}
	})
	return result
}
