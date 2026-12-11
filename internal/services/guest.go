package services

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// serviceUser is the login the daemon creates on every service VM, and the
// one it reaches the VM as.
const serviceUser = "nanocloud"

// LoadOrCreateKey returns the daemon's SSH identity for service VMs, creating
// it on first use. Only VMs the services manager creates trust it.
func LoadOrCreateKey(path string) (ssh.Signer, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		signer, perr := ssh.ParsePrivateKey(data)
		if perr != nil {
			return nil, fmt.Errorf("services: parse key %s: %w", path, perr)
		}
		return signer, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("services: read key: %w", err)
	}

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("services: generate key: %w", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "nano-cloud services")
	if err != nil {
		return nil, fmt.Errorf("services: encode key: %w", err)
	}
	// Write and rename, so a crash cannot leave a half-written key that fails
	// to parse on every later start.
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return nil, fmt.Errorf("services: write key: %w", err)
	}
	if _, err := tmp.Write(pem.EncodeToMemory(block)); err != nil {
		tmp.Close()           //nolint:errcheck
		os.Remove(tmp.Name()) //nolint:errcheck
		return nil, fmt.Errorf("services: write key: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name()) //nolint:errcheck
		return nil, fmt.Errorf("services: write key: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name()) //nolint:errcheck
		return nil, fmt.Errorf("services: write key: %w", err)
	}
	return ssh.NewSignerFromKey(priv)
}

// authorizedKey renders a public key as one authorized_keys line.
func authorizedKey(k ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))
}

// ErrHostKeyChanged means a service VM presented a different SSH host key
// from the one recorded when the daemon first reached it.
var ErrHostKeyChanged = errors.New("services: the VM's SSH host key has changed")

// Guest runs commands on service VMs.
type Guest interface {
	// Run runs cmd on the VM at ip as the service user and returns its
	// standard output. hostKey is the key recorded for the VM, empty on first
	// contact; seen is the key the VM presented, for the caller to record.
	Run(ctx context.Context, ip, hostKey, cmd string) (out string, seen string, err error)
	// Send is Run with input on stdin, for files too large for the command
	// line.
	Send(ctx context.Context, ip, hostKey, cmd string, input []byte) (out string, seen string, err error)
	// Stream is Send without the buffers: stdout is copied to stdout as it
	// arrives and stdin is read from stdin (nil for none), so output of any
	// size passes through. Only ctx bounds it. A command that exits non-zero
	// yields an *ExitError.
	Stream(ctx context.Context, ip, hostKey, cmd string, stdin io.Reader, stdout io.Writer) (seen string, err error)
}

// stderrTail is how much of a command's standard error an *ExitError keeps.
const stderrTail = 4096

// handshakeTimeout bounds connecting and authenticating; the command that
// follows is bounded by the context alone.
const handshakeTimeout = 30 * time.Second

// ExitError is a command that ran and exited non-zero. Stderr is the last
// stderrTail bytes of its standard error; the guest wrote them, so treat them
// as untrusted text. It unwraps to the underlying *ssh.ExitError.
type ExitError struct {
	Status int
	Stderr string
	err    error
}

func (e *ExitError) Error() string {
	if msg := strings.TrimSpace(e.Stderr); msg != "" {
		return e.err.Error() + ": " + msg
	}
	return e.err.Error()
}

func (e *ExitError) Unwrap() error { return e.err }

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

// errWriter remembers the first error from w and calls fail on it. The SSH
// session does not look at its stdout copy's error until the command has
// exited, so without the callback a full disk would leave the command blocked
// on a window nobody reads.
type errWriter struct {
	w    io.Writer
	fail func()
	err  error
}

func (e *errWriter) Write(p []byte) (int, error) {
	n, err := e.w.Write(p)
	if err != nil && e.err == nil {
		e.err = err
		e.fail()
	}
	return n, err
}

type sshGuest struct {
	signer ssh.Signer
	// port is the SSH port; 22 except in tests.
	port string
}

func (g *sshGuest) Run(ctx context.Context, ip, hostKey, cmd string) (string, string, error) {
	return g.Send(ctx, ip, hostKey, cmd, nil)
}

// Send keeps the 30 s default Run has always had, for callers whose context
// carries no deadline.
func (g *sshGuest) Send(ctx context.Context, ip, hostKey, cmd string, input []byte) (string, string, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	var stdin io.Reader
	if input != nil {
		stdin = bytes.NewReader(input)
	}
	var out bytes.Buffer
	seen, err := g.Stream(ctx, ip, hostKey, cmd, stdin, &out)
	return out.String(), seen, err
}

func (g *sshGuest) Stream(ctx context.Context, ip, hostKey, cmd string, stdin io.Reader, stdout io.Writer) (string, error) {
	var seen string
	config := &ssh.ClientConfig{
		User: serviceUser,
		Auth: []ssh.AuthMethod{ssh.PublicKeys(g.signer)},
		// Trust on first use: once recorded, a different host key is refused
		// rather than handed a command to run as root.
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			seen = authorizedKey(key)
			if hostKey != "" && seen != hostKey {
				return ErrHostKeyChanged
			}
			return nil
		},
		Timeout: 10 * time.Second,
	}

	addr := net.JoinHostPort(ip, g.port)
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", err
	}

	// Closing the connection is what unblocks every read and write below, so
	// cancellation and a failing writer both end up here.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(runCtx, func() { conn.Close() }) //nolint:errcheck
	defer stop()

	conn.SetDeadline(time.Now().Add(handshakeTimeout)) //nolint:errcheck // a failure shows up as a read error
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, config)
	if err != nil {
		conn.Close() //nolint:errcheck
		return seen, ctxOr(ctx, err)
	}
	conn.SetDeadline(time.Time{}) //nolint:errcheck
	client := ssh.NewClient(c, chans, reqs)
	defer client.Close() //nolint:errcheck

	session, err := client.NewSession()
	if err != nil {
		return seen, ctxOr(ctx, err)
	}
	defer session.Close() //nolint:errcheck

	out := &errWriter{w: stdout, fail: cancel}
	stderr := &tailBuffer{max: stderrTail}
	session.Stdout = out
	session.Stderr = stderr
	if stdin != nil {
		session.Stdin = stdin
	}
	err = session.Run(cmd)
	if out.err != nil {
		return seen, out.err
	}
	if err == nil {
		return seen, nil
	}
	if ctx.Err() != nil {
		return seen, ctx.Err()
	}
	var exit *ssh.ExitError
	if errors.As(err, &exit) {
		return seen, &ExitError{Status: exit.ExitStatus(), Stderr: string(stderr.buf), err: err}
	}
	if msg := strings.TrimSpace(string(stderr.buf)); msg != "" {
		return seen, fmt.Errorf("%w: %s", err, msg)
	}
	return seen, err
}

// ctxOr reports the context's error when it is why err happened: the closed
// connection otherwise surfaces as an opaque "use of closed network
// connection".
func ctxOr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
