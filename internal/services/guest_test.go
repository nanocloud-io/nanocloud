package services

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// testUserKey is a person's public key, as pasted into the create form.
var testUserKey = func() string {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	k, err := ssh.NewPublicKey(pub)
	if err != nil {
		panic(err)
	}
	return authorizedKey(k) + " dev@laptop"
}()

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestLoadOrCreateKey_CreatesOnceAndKeepsIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "service_ed25519")
	first, err := LoadOrCreateKey(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("key mode = %o, want 600", mode)
	}
	second, err := LoadOrCreateKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if authorizedKey(first.PublicKey()) != authorizedKey(second.PublicKey()) {
		t.Error("a second load made a new key; every service VM would lock the daemon out")
	}
}

// sshServer is a minimal SSH server: it accepts one client key and answers
// every exec request with handle's output.
func sshServer(t *testing.T, host ssh.Signer, client ssh.PublicKey, handle func(cmd string) (string, uint32)) string {
	t.Helper()
	return sshServerIn(t, host, client, func(cmd string, _ []byte) (string, uint32) { return handle(cmd) })
}

// sshServerIn is sshServer handing handle the command's standard input too.
func sshServerIn(t *testing.T, host ssh.Signer, client ssh.PublicKey, handle func(cmd string, in []byte) (string, uint32)) string {
	t.Helper()
	return sshServerStream(t, host, client, func(cmd string, ch ssh.Channel) uint32 {
		in, _ := io.ReadAll(ch)
		out, status := handle(cmd, in)
		ch.Write([]byte(out)) //nolint:errcheck // the client may be gone
		return status
	})
}

// sshServerStream hands handle the live channel, so a test can write output
// while the command is still "running" and read stdin as it arrives. The
// returned status is sent once handle returns.
func sshServerStream(t *testing.T, host ssh.Signer, client ssh.PublicKey, handle func(cmd string, ch ssh.Channel) uint32) string {
	t.Helper()
	config := &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() == serviceUser && authorizedKey(key) == authorizedKey(client) {
				return nil, nil
			}
			return nil, errors.New("unknown key")
		},
	}
	config.AddHostKey(host)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() }) //nolint:errcheck // best-effort cleanup in test
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveConn(conn, config, handle)
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return port
}

func serveConn(conn net.Conn, config *ssh.ServerConfig, handle func(string, ssh.Channel) uint32) {
	_, chans, reqs, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "session" {
			nc.Reject(ssh.UnknownChannelType, "session only") //nolint:errcheck
			continue
		}
		ch, requests, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			defer ch.Close() //nolint:errcheck // best-effort cleanup in test
			for req := range requests {
				if req.Type != "exec" {
					req.Reply(false, nil) //nolint:errcheck
					continue
				}
				var payload struct{ Command string }
				if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
					req.Reply(false, nil) //nolint:errcheck
					return
				}
				req.Reply(true, nil) //nolint:errcheck
				status := handle(payload.Command, ch)
				ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status})) //nolint:errcheck
				return
			}
		}()
	}
}

func TestSSHGuest_RunsACommandAndReportsTheHostKey(t *testing.T) {
	host, daemon := newSigner(t), newSigner(t)
	var ran string
	port := sshServer(t, host, daemon.PublicKey(), func(cmd string) (string, uint32) {
		ran = cmd
		return "ready\n", 0
	})
	g := &sshGuest{signer: daemon, port: port}

	out, seen, err := g.Run(context.Background(), "127.0.0.1", "", "cat /x")
	if err != nil {
		t.Fatal(err)
	}
	if out != "ready\n" || ran != "cat /x" {
		t.Errorf("out = %q after running %q", out, ran)
	}
	if seen != authorizedKey(host.PublicKey()) {
		t.Errorf("seen host key = %q", seen)
	}
	// With the key recorded, the same host is still accepted.
	if _, _, err := g.Run(context.Background(), "127.0.0.1", seen, "true"); err != nil {
		t.Fatalf("second run with the recorded key: %v", err)
	}
}

func TestSSHGuest_RefusesAChangedHostKey(t *testing.T) {
	host, daemon := newSigner(t), newSigner(t)
	called := false
	port := sshServer(t, host, daemon.PublicKey(), func(string) (string, uint32) {
		called = true
		return "", 0
	})
	g := &sshGuest{signer: daemon, port: port}
	recorded := authorizedKey(newSigner(t).PublicKey())

	_, _, err := g.Run(context.Background(), "127.0.0.1", recorded, "sudo cat /etc/shadow")
	if !errors.Is(err, ErrHostKeyChanged) {
		t.Fatalf("err = %v, want ErrHostKeyChanged", err)
	}
	if called {
		t.Error("ran a command on a host whose key had changed")
	}
}

func TestSSHGuest_ReportsAFailedCommand(t *testing.T) {
	host, daemon := newSigner(t), newSigner(t)
	port := sshServer(t, host, daemon.PublicKey(), func(string) (string, uint32) { return "", 1 })
	g := &sshGuest{signer: daemon, port: port}
	if _, _, err := g.Run(context.Background(), "127.0.0.1", "", "false"); err == nil {
		t.Fatal("a command exiting 1 reported success")
	}
}

func TestSSHGuest_SendsInput(t *testing.T) {
	host, daemon := newSigner(t), newSigner(t)
	var got []byte
	port := sshServerIn(t, host, daemon.PublicKey(), func(_ string, in []byte) (string, uint32) {
		got = in
		return "", 0
	})
	g := &sshGuest{signer: daemon, port: port}
	want := bytes.Repeat([]byte("dashboard "), 50000)
	if _, _, err := g.Send(context.Background(), "127.0.0.1", "", "cat > /x", want); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("the VM read %d bytes, want %d", len(got), len(want))
	}
}

// countingWriter tells a test how many bytes have reached it, and when a
// threshold was crossed.
type countingWriter struct {
	mu   sync.Mutex
	n    int
	h    hash.Hash
	at   int
	hit  chan struct{}
	once sync.Once
}

func newCountingWriter(at int) *countingWriter {
	return &countingWriter{h: sha256.New(), at: at, hit: make(chan struct{})}
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.h.Write(p)
	w.n += len(p)
	if w.n >= w.at {
		w.once.Do(func() { close(w.hit) })
	}
	return len(p), nil
}

func TestSSHGuest_StreamsBothWays(t *testing.T) {
	const size = 10 << 20
	host, daemon := newSigner(t), newSigner(t)
	payload := bytes.Repeat([]byte("0123456789abcdef"), size/16)
	wantSum := sha256.Sum256(payload)

	release := make(chan struct{})
	var gotIn []byte
	port := sshServerStream(t, host, daemon.PublicKey(), func(_ string, ch ssh.Channel) uint32 {
		gotIn, _ = io.ReadAll(ch)
		ch.Write(payload) //nolint:errcheck // the client may be gone
		// The command is still running: only a client that streams has the
		// output by now.
		<-release
		return 0
	})
	g := &sshGuest{signer: daemon, port: port}

	w := newCountingWriter(size)
	done := make(chan error, 1)
	go func() {
		_, err := g.Stream(context.Background(), "127.0.0.1", "", "cat", bytes.NewReader(payload), w)
		done <- err
	}()

	select {
	case <-w.hit:
	case <-time.After(10 * time.Second):
		t.Error("the writer had not received the output while the command was still running; Stream is buffering")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotIn, payload) {
		t.Errorf("the command read %d bytes of stdin, want %d", len(gotIn), len(payload))
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.n != size || !bytes.Equal(w.h.Sum(nil), wantSum[:]) {
		t.Errorf("writer got %d bytes, want %d identical ones", w.n, size)
	}
}

func TestSSHGuest_StreamRefusesAChangedHostKey(t *testing.T) {
	host, daemon := newSigner(t), newSigner(t)
	called := false
	port := sshServerStream(t, host, daemon.PublicKey(), func(string, ssh.Channel) uint32 {
		called = true
		return 0
	})
	g := &sshGuest{signer: daemon, port: port}
	recorded := authorizedKey(newSigner(t).PublicKey())

	_, err := g.Stream(context.Background(), "127.0.0.1", recorded, "true", nil, io.Discard)
	if !errors.Is(err, ErrHostKeyChanged) {
		t.Fatalf("err = %v, want ErrHostKeyChanged", err)
	}
	if called {
		t.Error("ran a command on a host whose key had changed")
	}
}

func TestSSHGuest_StreamReportsTheExitStatusAndABoundedStderrTail(t *testing.T) {
	host, daemon := newSigner(t), newSigner(t)
	const secret = "hunter2-canary"
	port := sshServerStream(t, host, daemon.PublicKey(), func(_ string, ch ssh.Channel) uint32 {
		ch.Stderr().Write(bytes.Repeat([]byte("early noise "), 5000)) //nolint:errcheck
		ch.Stderr().Write([]byte("pg_dump: the real reason"))         //nolint:errcheck
		return 3
	})
	g := &sshGuest{signer: daemon, port: port}

	_, err := g.Stream(context.Background(), "127.0.0.1", "", "pg_dump --note "+secret, nil, io.Discard)
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Status != 3 {
		t.Fatalf("err = %v, want an *ExitError with status 3", err)
	}
	if !strings.HasSuffix(exit.Stderr, "pg_dump: the real reason") {
		t.Errorf("stderr tail lost the end of the output: %q", exit.Stderr)
	}
	if len(exit.Stderr) > stderrTail {
		t.Errorf("stderr tail is %d bytes, cap is %d", len(exit.Stderr), stderrTail)
	}
	if strings.Contains(err.Error(), secret) {
		t.Error("the error echoed the command line")
	}
}

func TestSSHGuest_StreamStopsWhenTheContextIsCancelled(t *testing.T) {
	host, daemon := newSigner(t), newSigner(t)
	started, hang := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(hang) })
	port := sshServerStream(t, host, daemon.PublicKey(), func(string, ssh.Channel) uint32 {
		close(started)
		<-hang
		return 0
	})
	g := &sshGuest{signer: daemon, port: port}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := g.Stream(ctx, "127.0.0.1", "", "sleep 1d", nil, io.Discard)
		done <- err
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stream ignored the cancelled context")
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestSSHGuest_StreamReturnsAWriterErrorInsteadOfHanging(t *testing.T) {
	host, daemon := newSigner(t), newSigner(t)
	port := sshServerStream(t, host, daemon.PublicKey(), func(_ string, ch ssh.Channel) uint32 {
		// More than the channel window, so a client that stops reading
		// would leave the command blocked on its own output forever.
		ch.Write(bytes.Repeat([]byte("x"), 8<<20)) //nolint:errcheck
		return 0
	})
	g := &sshGuest{signer: daemon, port: port}

	diskFull := errors.New("no space left on device")
	done := make(chan error, 1)
	go func() {
		_, err := g.Stream(context.Background(), "127.0.0.1", "", "dump", nil, failingWriter{diskFull})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, diskFull) {
			t.Errorf("err = %v, want the writer's error", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a failing writer left the session hanging")
	}
}
