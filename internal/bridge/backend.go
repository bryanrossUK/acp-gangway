// Package bridge connects a WebSocket to an agent backend, one JSON-RPC
// message per frame and per line. It never parses ACP.
package bridge

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sort"
	"sync"
	"syscall"
	"time"
)

// Stream is one open conversation with an agent.
type Stream interface {
	// Send delivers one message to the agent.
	Send(msg []byte) error
	// Recv returns the agent's next message, or io.EOF once it has finished.
	Recv() ([]byte, error)
	// Close stops the agent. It is safe to call more than once.
	Close() error
}

// Backend opens a fresh Stream for each client connection. CommandBackend is
// the only implementation; a backend for agents that already listen on a
// socket would fit the same interface.
type Backend interface {
	Open(ctx context.Context, connID string) (Stream, error)
}

// ErrTooLarge is returned by Recv when the agent writes a line longer than the
// limit.
var ErrTooLarge = errors.New("message exceeds max_message_bytes")

// CommandBackend runs Argv as a child process per connection, talking over
// ordinary pipes (never a socket: Hermes stalls if its stdin is one).
type CommandBackend struct {
	Agent      string
	Argv       []string
	Dir        string
	Env        map[string]string // added to the relay's environment
	MaxMessage int
	KillGrace  time.Duration // between SIGTERM and SIGKILL; default 5s
	Log        *slog.Logger
}

// Workdir is the folder the agent runs in, which the relay tells a client
// when it pairs.
func (b *CommandBackend) Workdir() string { return b.Dir }

func (b *CommandBackend) Open(ctx context.Context, connID string) (Stream, error) {
	log := b.Log
	if log == nil {
		log = slog.Default()
	}
	log = log.With("agent", b.Agent, "conn", connID)

	cmd := exec.Command(b.Argv[0], b.Argv[1:]...)
	cmd.Dir = b.Dir
	cmd.Env = os.Environ()
	keys := make([]string, 0, len(b.Env))
	for k := range b.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		cmd.Env = append(cmd.Env, k+"="+b.Env[k])
	}
	// Its own process group, so wrappers like npx don't leave orphans.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	// Explicit os.Pipe pairs: the child gets real pipes, and cmd.Wait never
	// closes our ends underneath a reader.
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		return nil, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, errW
	if err := cmd.Start(); err != nil {
		for _, f := range []*os.File{inR, inW, outR, outW, errR, errW} {
			f.Close()
		}
		return nil, fmt.Errorf("starting %s: %w", b.Argv[0], err)
	}
	inR.Close()
	outW.Close()
	errW.Close()
	log.Debug("agent started", "pid", cmd.Process.Pid)

	max := b.MaxMessage
	if max <= 0 {
		max = 16 << 20
	}
	grace := b.KillGrace
	if grace <= 0 {
		grace = 5 * time.Second
	}
	s := &cmdStream{
		cmd:   cmd,
		stdin: inW,
		out:   outR,
		rd:    bufio.NewReaderSize(outR, 64<<10),
		max:   max,
		grace: grace,
		done:  make(chan struct{}),
		log:   log,
	}
	go s.logStderr(errR)
	go func() {
		cmd.Wait()
		close(s.done)
		log.Debug("agent exited", "status", cmd.ProcessState.String())
		// A grandchild may still hold stdout open. Give the reader time to
		// drain what the agent wrote, then end Recv with EOF regardless.
		time.AfterFunc(2*time.Second, func() { s.out.Close() })
	}()
	return s, nil
}

type cmdStream struct {
	cmd   *exec.Cmd
	stdin *os.File
	out   *os.File
	rd    *bufio.Reader
	max   int
	grace time.Duration
	log   *slog.Logger

	wmu  sync.Mutex
	once sync.Once
	done chan struct{}
}

func (s *cmdStream) Send(msg []byte) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	buf := make([]byte, 0, len(msg)+1)
	buf = append(buf, msg...)
	buf = append(buf, '\n')
	_, err := s.stdin.Write(buf)
	return err
}

func (s *cmdStream) Recv() ([]byte, error) {
	for {
		line, err := ReadLine(s.rd, s.max)
		if errors.Is(err, os.ErrClosed) {
			err = io.EOF
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		line = bytes.TrimRight(line, "\r")
		if len(bytes.TrimSpace(line)) > 0 {
			return line, nil
		}
		if err != nil {
			return nil, io.EOF
		}
	}
}

// ReadLine reads one newline-terminated message of at most max bytes from rd,
// returning it without the trailing newline. On EOF whatever was read is
// returned alongside the error.
func ReadLine(rd *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		frag, err := rd.ReadSlice('\n')
		if len(line)+len(frag) > max+1 {
			return nil, ErrTooLarge
		}
		line = append(line, frag...)
		switch {
		case err == nil:
			return line[:len(line)-1], nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default:
			return line, err
		}
	}
}

func (s *cmdStream) logStderr(r *os.File) {
	defer r.Close()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		s.log.Debug("agent stderr", "line", sc.Text())
	}
}

// Close closes stdin, sends SIGTERM to the process group and escalates to
// SIGKILL after the grace period.
func (s *cmdStream) Close() error {
	s.once.Do(func() {
		// Never take wmu here: a Send blocked on a full pipe (an agent that
		// stopped reading stdin) would hold it forever. Closing the file is
		// safe against a concurrent Write and unblocks it.
		s.stdin.Close()
		pgid := s.cmd.Process.Pid
		select {
		case <-s.done:
		default:
			syscall.Kill(-pgid, syscall.SIGTERM)
			select {
			case <-s.done:
			case <-time.After(s.grace):
				s.log.Warn("agent ignored SIGTERM; killing")
				syscall.Kill(-pgid, syscall.SIGKILL)
				<-s.done
			}
		}
		// Anything else left in the group (e.g. a grandchild) goes too.
		syscall.Kill(-pgid, syscall.SIGKILL)
		s.out.Close()
	})
	return nil
}
