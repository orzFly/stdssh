package session

import (
	"io"
	"os"
	"os/exec"
	"syscall"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// openPTY opens a new pty pair sized per req. The returned slave is what the
// caller passes to attachPTY; the master is what we read/write from the parent
// side. Both must be closed on error before returning.
func openPTY(req *ptyRequest) (master, slave *os.File, err error) {
	master, slave, err = pty.Open()
	if err != nil {
		return nil, nil, err
	}
	master, err = makePollable(master)
	if err != nil {
		_ = master.Close()
		_ = slave.Close()
		return nil, nil, err
	}
	if err := setPTYSize(master, req.Rows, req.Columns, req.Width, req.Height); err != nil {
		_ = master.Close()
		_ = slave.Close()
		return nil, nil, err
	}
	return master, slave, nil
}

// makePollable duplicates f with O_CLOEXEC and O_NONBLOCK and wraps the dup in
// a fresh *os.File so Go registers it with the runtime netpoller. creack/pty's
// Open() opens /dev/ptmx in blocking mode and calls f.Fd(), which leaves the
// returned *os.File non-pollable; closing a non-pollable *os.File while an
// io.Copy goroutine is blocked in Read defers the kernel close(2) until Read
// returns, leaking the fd and preventing kernel SIGHUP delivery to the PTY
// foreground process group on disconnect.
func makePollable(f *os.File) (*os.File, error) {
	dupFD, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return f, err
	}
	if err := unix.SetNonblock(dupFD, true); err != nil {
		_ = unix.Close(dupFD)
		return f, err
	}
	nf := os.NewFile(uintptr(dupFD), f.Name())
	_ = f.Close()
	return nf, nil
}

// setPTYSize updates the PTY window size via SyscallConn so it never calls
// master.Fd() (which would permanently switch master back to blocking mode).
func setPTYSize(master *os.File, rows, cols, width, height uint32) error {
	ws := &unix.Winsize{
		Row:    uint16(rows),
		Col:    uint16(cols),
		Xpixel: uint16(width),
		Ypixel: uint16(height),
	}
	sc, err := master.SyscallConn()
	if err != nil {
		return err
	}
	var ioctlErr error
	if err := sc.Control(func(fd uintptr) {
		ioctlErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, ws)
	}); err != nil {
		return err
	}
	return ioctlErr
}

// attachPTY wires cmd to slave (as its controlling tty), starts it, then closes
// slave in the parent and spins up the master<->channel copy goroutines. The
// caller retains ownership of master on error.
func (s *sessionState) attachPTY(cmd *exec.Cmd, master, slave *os.File) error {
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
	cmd.SysProcAttr.Setctty = true

	if err := cmd.Start(); err != nil {
		return err
	}
	_ = slave.Close()

	s.mu.Lock()
	s.ptyMaster = master
	s.mu.Unlock()

	go func() { _, _ = io.Copy(master, s.ch) }()
	go func() { _, _ = io.Copy(s.ch, master) }()
	return nil
}

func (s *sessionState) handleWindowChange(req *windowChangeRequest) {
	s.mu.Lock()
	master := s.ptyMaster
	s.mu.Unlock()
	if master == nil {
		return
	}
	_ = setPTYSize(master, req.Rows, req.Columns, req.Width, req.Height)
}
