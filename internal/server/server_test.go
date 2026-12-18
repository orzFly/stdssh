package server

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"stdssh/internal/hostkey"
)

func setupPair(t *testing.T, cfg Config) (*ssh.Client, <-chan error) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	serverDone := make(chan error, 1)
	go func() {
		raw, err := ln.Accept()
		if err != nil {
			serverDone <- err
			return
		}
		serverDone <- Run(context.Background(), raw, cfg)
	}()

	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cliConn, chans, reqs, err := ssh.NewClientConn(raw, raw.RemoteAddr().String(), &ssh.ClientConfig{
		User:            "test",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	client := ssh.NewClient(cliConn, chans, reqs)
	t.Cleanup(func() { client.Close() })
	return client, serverDone
}

func testConfig(t *testing.T) Config {
	t.Helper()
	signer, err := hostkey.FromSeed("server-test")
	if err != nil {
		t.Fatal(err)
	}
	return Config{
		HostKey:      signer,
		AllowPTY:     true,
		AllowSFTP:    true,
		AllowForward: true,
	}
}

func TestRunExec(t *testing.T) {
	client, serverDone := setupPair(t, testConfig(t))

	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	out, err := sess.Output("echo hello")
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != "hello" {
		t.Errorf("output = %q, want hello", got)
	}

	_ = client.Close()
	if err := <-serverDone; err != nil {
		t.Errorf("server: %v", err)
	}
}

func TestRunExitStatus(t *testing.T) {
	client, serverDone := setupPair(t, testConfig(t))

	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	err = sess.Run("exit 42")
	if err == nil {
		t.Fatal("expected error for exit 42")
	}
	if exitErr, ok := err.(*ssh.ExitError); !ok || exitErr.ExitStatus() != 42 {
		t.Errorf("exit status: got %v, want 42", err)
	}

	_ = client.Close()
	if err := <-serverDone; err != nil {
		t.Errorf("server: %v", err)
	}
}

func TestRunContextCancel(t *testing.T) {
	signer, err := hostkey.FromSeed("server-test-cancel")
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		HostKey:      signer,
		AllowPTY:     true,
		AllowForward: true,
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	serverDone := make(chan error, 1)
	go func() {
		raw, err := ln.Accept()
		if err != nil {
			serverDone <- err
			return
		}
		serverDone <- Run(ctx, raw, cfg)
	}()

	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cliConn, chans, reqs, err := ssh.NewClientConn(raw, raw.RemoteAddr().String(), &ssh.ClientConfig{
		User:            "test",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	client := ssh.NewClient(cliConn, chans, reqs)
	defer client.Close()

	cancel()

	select {
	case err := <-serverDone:
		if err != nil {
			t.Errorf("server: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not shut down after context cancel")
	}
}

func waitForProcessGone(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return syscall.Kill(pid, 0) != nil
}

func parsePIDPair(t *testing.T, line string) (int, int) {
	t.Helper()
	var parentPID, grandPID int
	if _, err := fmt.Sscanf(strings.TrimSpace(line), "P=%d G=%d", &parentPID, &grandPID); err != nil || parentPID <= 0 || grandPID <= 0 {
		t.Fatalf("failed to parse PID pair from %q: %v", line, err)
	}
	return parentPID, grandPID
}

// Default disconnect behavior matches OpenSSH: closing a non-PTY connection
// closes pipes without signaling the remote process group, so backgrounded
// children (such as VSCode's shared code-server) survive.
func TestRunDisconnectPreservesNonPTYBackgroundByDefault(t *testing.T) {
	client, serverDone := setupPair(t, testConfig(t))

	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start("sleep 30 </dev/null >/dev/null 2>&1 & echo P=$$ G=$!; wait"); err != nil {
		t.Fatal(err)
	}

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read pid line: %v", err)
	}
	parentPID, grandPID := parsePIDPair(t, line)
	t.Cleanup(func() {
		_ = syscall.Kill(-parentPID, syscall.SIGKILL)
		_ = syscall.Kill(grandPID, syscall.SIGKILL)
	})

	_ = client.Close()

	select {
	case err := <-serverDone:
		if err != nil {
			t.Fatalf("server: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not exit promptly after client disconnect")
	}

	time.Sleep(300 * time.Millisecond)
	if err := syscall.Kill(grandPID, 0); err != nil {
		t.Errorf("background grandchild pid %d died on default non-PTY disconnect: %v", grandPID, err)
	}
}

// Default disconnect behavior closes the child's stdin pipe so shells reading
// stdin observe EOF and exit cleanly on their own.
func TestRunDisconnectClosesNonPTYStdinByDefault(t *testing.T) {
	client, serverDone := setupPair(t, testConfig(t))
	marker := filepath.Join(t.TempDir(), "eof")

	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	// A nil Session.Stdin would send EOF as soon as Start returns.
	// Keep the write end open until the transport itself is closed.
	if _, err := sess.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	cmd := fmt.Sprintf("echo READY; cat >/dev/null; echo EOF > %q", marker)
	if err := sess.Start(cmd); err != nil {
		t.Fatal(err)
	}

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "READY" {
		t.Fatalf("read READY: line=%q err=%v", line, err)
	}

	_ = client.Close()

	select {
	case err := <-serverDone:
		if err != nil {
			t.Fatalf("server: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not exit promptly after client disconnect")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(marker); err == nil && strings.TrimSpace(string(b)) == "EOF" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("child did not observe stdin EOF and write %s", marker)
}

// Default PTY disconnect closes the PTY master so the kernel sends SIGHUP to
// the foreground process group (matching OpenSSH session_pty_cleanup2).
func TestRunDisconnectPTYDeliversKernelHUPByDefault(t *testing.T) {
	client, serverDone := setupPair(t, testConfig(t))

	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start("echo READY:$$; exec sleep 30"); err != nil {
		t.Fatal(err)
	}

	reader := bufio.NewReader(stdout)
	var childPID int
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read READY from PTY: %v", err)
		}
		line = strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(line, "READY:"); ok {
			pid, err := strconv.Atoi(strings.TrimSpace(after))
			if err != nil || pid <= 1 {
				t.Fatalf("parse PTY pid from %q: %v", line, err)
			}
			childPID = pid
			break
		}
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-childPID, syscall.SIGKILL)
	})

	// Exercise window-change before disconnecting to ensure resizing never
	// switches the PTY master back to blocking mode (which would prevent
	// master.Close() from delivering kernel SIGHUP while Read is parked).
	if err := sess.WindowChange(40, 120); err != nil {
		t.Fatalf("WindowChange: %v", err)
	}

	_ = client.Close()

	select {
	case err := <-serverDone:
		if err != nil {
			t.Fatalf("server: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not exit promptly after PTY disconnect")
	}

	if !waitForProcessGone(childPID, 2*time.Second) {
		t.Errorf("PTY foreground process pid %d did not exit on PTY master close", childPID)
	}
}

// Default PTY disconnect must not escalate to SIGKILL or stall for a grace
// period when a process ignores SIGHUP (e.g. nohup), matching OpenSSH.
func TestRunDisconnectPTYPreservesNoHUPByDefault(t *testing.T) {
	client, serverDone := setupPair(t, testConfig(t))

	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start("trap '' HUP; sleep 30 </dev/null >/dev/null 2>&1 & echo P=$$ G=$!; wait"); err != nil {
		t.Fatal(err)
	}

	reader := bufio.NewReader(stdout)
	var parentPID, grandPID int
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read PID pair from PTY: %v", err)
		}
		if strings.Contains(line, "P=") && strings.Contains(line, "G=") {
			parentPID, grandPID = parsePIDPair(t, line)
			break
		}
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-parentPID, syscall.SIGKILL)
		_ = syscall.Kill(grandPID, syscall.SIGKILL)
	})

	start := time.Now()
	_ = client.Close()

	select {
	case err := <-serverDone:
		if err != nil {
			t.Fatalf("server: %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("server stalled on PTY disconnect instead of returning promptly")
	}
	if elapsed := time.Since(start); elapsed >= 1*time.Second {
		t.Errorf("server took %v to return on PTY disconnect, expected prompt exit", elapsed)
	}

	time.Sleep(300 * time.Millisecond)
	if err := syscall.Kill(grandPID, 0); err != nil {
		t.Errorf("nohup PTY background pid %d died on default disconnect: %v", grandPID, err)
	}
}

// Opt-in KillOnDisconnect restores strong cleanup: SIGHUP (then SIGKILL after
// grace) tears down the whole session process group including grandchildren.
func TestRunDisconnectKillsGroupWhenEnabled(t *testing.T) {
	cfg := testConfig(t)
	cfg.KillOnDisconnect = true
	client, serverDone := setupPair(t, cfg)

	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start("sleep 30 </dev/null >/dev/null 2>&1 & echo P=$$ G=$!; wait"); err != nil {
		t.Fatal(err)
	}

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read pid line: %v", err)
	}
	parentPID, grandPID := parsePIDPair(t, line)
	t.Cleanup(func() {
		_ = syscall.Kill(-parentPID, syscall.SIGKILL)
		_ = syscall.Kill(grandPID, syscall.SIGKILL)
	})

	_ = client.Close()

	select {
	case err := <-serverDone:
		if err != nil {
			t.Fatalf("server: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not shut down after disconnect with KillOnDisconnect=true")
	}

	if !waitForProcessGone(parentPID, 2*time.Second) {
		t.Errorf("parent pid %d still alive after KillOnDisconnect", parentPID)
	}
	if !waitForProcessGone(grandPID, 2*time.Second) {
		t.Errorf("grandchild pid %d still alive after KillOnDisconnect", grandPID)
	}
}
