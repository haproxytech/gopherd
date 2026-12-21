// Copyright 2026 HAProxy Technologies LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package control provides a Unix socket server and CLI client for runtime service control.
package control

import (
	"bufio"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

// DefaultSocketMode is the default Unix socket file permission.
// 0o600 matches the owner-only uid check in handleConn: a looser mode would
// let same-group peers open the socket only to be rejected at the first
// command. Broadening access is done via an explicit socket-mode in config.
const DefaultSocketMode = os.FileMode(0o600)

// DefaultSocketPath is the default Unix socket path.
const DefaultSocketPath = "/run/gopherd.sock"

// ErrSocketPathHeld reports that a node gopherd could not replace occupies
// the socket path (e.g. another uid's socket in a sticky directory). Serving
// without the control socket would leave that node as the endpoint clients
// and GOPHERD_SOCKET-exporting services reach, so callers must not continue.
var ErrSocketPathHeld = errors.New("socket path is held by a node gopherd cannot replace")

// Server listens on a Unix socket and handles service control commands.
type Server struct {
	listener net.Listener

	// Callbacks wired from main.
	StartFn   func(name string, opts ActionOptions) (string, error)
	StopFn    func(name string, opts ActionOptions) (string, error)
	RestartFn func(name string, opts ActionOptions) (string, error)
	StatusFn  func(name string) (string, error)
	SignalFn  func(name, signal string) (string, error)
	ReloadFn  func() (string, error)
	StatsFn   func() string
	// JSON variants for `status -o json` and `status <svc> -o json`. Wired by
	// the daemon; nil means JSON output is not supported by this server.
	StatsJSONFn  func() string
	StatusJSONFn func(name string) (string, error)
	// LogsFn returns recent lines and a subscribe channel (nil if not follow mode).
	// The unsubscribe func must be called when done.
	LogsFn func(name string, follow bool) (recent [][]byte, ch <-chan []byte, unsub func(), err error)

	// done is closed by Stop() so long-running handlers (currently only
	// `logs -f` streaming) return immediately instead of blocking on their log
	// channel. Otherwise an idle streaming client holds handlersWg open until it
	// disconnects, blocking clean shutdown.
	done chan struct{}

	SocketPath string

	// handlersWg tracks in-flight handleConn goroutines so Stop() can wait for
	// them before the daemon closes channels (e.g. restartCh) a handler may
	// still write to via RestartFn / ReloadFn.
	handlersWg sync.WaitGroup

	mu         sync.Mutex
	socketMode os.FileMode

	closed bool
}

// Config defines control socket configuration.
type Config struct {
	SocketPath string
	SocketMode os.FileMode
}

// NewServer creates a new control server.
func NewServer(cfg Config) *Server {
	path := cfg.SocketPath
	if path == "" {
		path = DefaultSocketPath
	}
	mode := cfg.SocketMode
	if mode == 0 {
		mode = DefaultSocketMode
	}
	return &Server{SocketPath: path, socketMode: mode, done: make(chan struct{})}
}

// Start begins listening.
func (cs *Server) Start() error {
	// Reject a symlink at the socket path before removing it (TOCTOU guard).
	if info, err := os.Lstat(cs.SocketPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("control socket: %s is a symlink, refusing to replace", cs.SocketPath)
		}
		if err := os.Remove(cs.SocketPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("control socket: remove stale %s: %w: %w", cs.SocketPath, ErrSocketPathHeld, err)
		}
	}

	// Restrictive umask so the socket is never world-accessible between
	// creation and Chmod.
	oldMask := syscall.Umask(0o077)
	ln, err := net.Listen("unix", cs.SocketPath)
	syscall.Umask(oldMask)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return fmt.Errorf("control socket: %w: %w", ErrSocketPathHeld, err)
		}
		return fmt.Errorf("control socket: %w", err)
	}
	// Post-bind check: a symlink planted between Remove and Listen could redirect
	// bind(2) to another target. Confirm we bound a real socket; fail closed if not.
	postInfo, err := os.Lstat(cs.SocketPath)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("control socket: post-bind lstat %s: %w", cs.SocketPath, err)
	}
	if postInfo.Mode()&os.ModeSymlink != 0 || postInfo.Mode()&os.ModeSocket == 0 {
		_ = ln.Close()
		_ = os.Remove(cs.SocketPath)
		return fmt.Errorf("control socket: %s is not a socket after bind (mode %s); refusing to serve", cs.SocketPath, postInfo.Mode())
	}
	if err := os.Chmod(cs.SocketPath, cs.socketMode); err != nil {
		log.Printf("warning: control socket: chmod %s: %v", cs.SocketPath, err)
	}

	cs.listener = ln
	go cs.acceptLoop()
	return nil
}

const (
	// maxConns is the maximum number of concurrent control socket connections
	// for one-shot commands (start, stop, status, etc.).
	maxConns = 64
	// maxStreaming is the maximum number of concurrent streaming connections
	// (logs -f). Tracked separately so streaming cannot starve one-shot command slots.
	maxStreaming = 16
)

func (cs *Server) acceptLoop() {
	sem := make(chan struct{}, maxConns)
	streamSem := make(chan struct{}, maxStreaming)
	for {
		conn, err := cs.listener.Accept()
		if err != nil {
			cs.mu.Lock()
			closed := cs.closed
			cs.mu.Unlock()
			if closed {
				return
			}
			log.Printf("control socket: accept error: %v", err)
			time.Sleep(5 * time.Millisecond)
			continue
		}
		select {
		case sem <- struct{}{}:
			// Register the handler under cs.mu, and only while the server is
			// open: Stop sets closed under the same lock before it waits, so
			// every Add happens before that Wait or not at all.
			cs.mu.Lock()
			if cs.closed {
				cs.mu.Unlock()
				<-sem
				_ = conn.Close()
				return
			}
			cs.handlersWg.Go(func() {
				cs.handleConn(conn, sem, streamSem)
			})
			cs.mu.Unlock()
		default:
			// At capacity.
			_ = conn.Close()
		}
	}
}

// connReadTimeout is the maximum time to wait for a client to send a command.
// Prevents slowloris-style attacks that hold connection slots indefinitely.
const connReadTimeout = 5 * time.Second

// connWriteTimeout is the maximum time allowed to write a response to a client.
// Prevents stalled readers from holding connection slots indefinitely.
const connWriteTimeout = 10 * time.Second

// streamIdleTimeout caps how long a `logs -f` subscription may sit quiet.
// Without it, sessions on silent services could permanently hold every
// streaming slot. Set above the client's read idle timeout so a live session
// is closed by the client, not pre-emptively by the server.
const streamIdleTimeout = 1 * time.Hour

func (cs *Server) handleConn(conn net.Conn, cmdSem, streamSem chan struct{}) {
	// Centralise semaphore release and panic recovery so no path leaks a
	// cmdSem slot, including panics inside a callback.
	cmdReleased := false
	releaseCmd := func() {
		if !cmdReleased {
			cmdReleased = true
			<-cmdSem
		}
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("control: handleConn panic: %v", r)
		}
		releaseCmd()
		_ = conn.Close()
	}()

	_ = conn.SetReadDeadline(time.Now().Add(connReadTimeout))
	scanner := bufio.NewScanner(conn)
	if !scanner.Scan() {
		return
	}
	line := strings.TrimSpace(scanner.Text())
	if line == "" {
		return
	}

	uid := peerUID(conn)
	// Defense-in-depth on top of the 0600 socket mode: only root or the daemon's
	// own user may issue commands. uid == -1 (non-Linux) falls back to filesystem
	// permissions alone.
	if uid != -1 && uid != 0 && uid != os.Geteuid() {
		log.Printf("control: uid=%d rejected: permission denied", uid)
		_ = conn.SetWriteDeadline(time.Now().Add(connWriteTimeout))
		fmt.Fprintf(conn, "error: permission denied\n")
		return
	}
	log.Printf("control: uid=%d cmd=%q", uid, line)

	// Clear deadline for command handling (logs -f may stream indefinitely).
	_ = conn.SetReadDeadline(time.Time{})

	parts := strings.Fields(line)
	// Streaming commands swap their command slot for a streaming slot so they
	// cannot starve one-shot commands.
	if parts[0] == "logs" {
		releaseCmd()
		select {
		case streamSem <- struct{}{}:
			defer func() { <-streamSem }()
			cs.handleLogs(conn, parts)
		default:
			_ = conn.SetWriteDeadline(time.Now().Add(connWriteTimeout))
			fmt.Fprintf(conn, "error: too many streaming connections\n")
		}
		return
	}

	resp := cs.handleCommand(parts)
	_ = conn.SetWriteDeadline(time.Now().Add(connWriteTimeout))
	fmt.Fprintf(conn, "%s\n", resp)
}

// parseStatusArgs extracts the optional service name and `-o <fmt>` flag from
// the trailing arguments of a `status` command. Returns an error string (to
// be returned to the client) on malformed input.
func parseStatusArgs(args []string) (svcName, format, errMsg string) {
	for i := 0; i < len(args); i++ {
		if args[i] == "-o" {
			if i+1 >= len(args) {
				return "", "", "error: -o requires a format (try: json)"
			}
			if args[i+1] != "json" {
				return "", "", fmt.Sprintf("error: unknown output format %q (try: json)", args[i+1])
			}
			format = "json"
			i++
			continue
		}
		if svcName != "" {
			return "", "", fmt.Sprintf("error: status takes at most one service name, got extra %q", args[i])
		}
		svcName = args[i]
	}
	return svcName, format, ""
}

func (cs *Server) handleCommand(parts []string) string {
	if len(parts) == 0 {
		return "error: empty command"
	}

	cmd := parts[0]

	switch cmd {
	case "status":
		// Bare "status" returns the overview table. With a service name it
		// returns the single-service line. The optional `-o <fmt>` flag (only
		// "json" today) switches the output to a machine-readable form.
		svcName, format, perr := parseStatusArgs(parts[1:])
		if perr != "" {
			return perr
		}
		if svcName == "" {
			if format == "json" {
				if cs.StatsJSONFn == nil {
					return "error: status -o json not supported"
				}
				return cs.StatsJSONFn()
			}
			if cs.StatsFn == nil {
				return "error: status not supported"
			}
			return cs.StatsFn()
		}
		if format == "json" {
			if cs.StatusJSONFn == nil {
				return "error: status -o json not supported"
			}
			msg, err := cs.StatusJSONFn(svcName)
			if err != nil {
				return fmt.Sprintf("error: %v", err)
			}
			return msg
		}
		if cs.StatusFn == nil {
			return "error: status not supported"
		}
		msg, err := cs.StatusFn(svcName)
		if err != nil {
			return fmt.Sprintf("error: %v", err)
		}
		return msg

	case "start", "stop", "restart":
		if len(parts) < 2 {
			return fmt.Sprintf("error: %s requires a service name", cmd)
		}
		name := parts[1]
		extra, opts, err := extractWaitFlags(parts[2:])
		if err != nil {
			return fmt.Sprintf("error: %v", err)
		}
		if len(extra) > 0 {
			return fmt.Sprintf("error: %s: unexpected argument %q", cmd, extra[0])
		}
		var fn func(string, ActionOptions) (string, error)
		switch cmd {
		case "start":
			fn = cs.StartFn
		case "stop":
			fn = cs.StopFn
		case "restart":
			fn = cs.RestartFn
		}
		if fn == nil {
			return fmt.Sprintf("error: %s not supported", cmd)
		}
		msg, err := fn(name, opts)
		if err != nil {
			return fmt.Sprintf("error: %v", err)
		}
		return msg

	case "signal":
		if len(parts) < 3 {
			return "error: signal requires <service> <signal-name>"
		}
		if cs.SignalFn == nil {
			return "error: signal not supported"
		}
		msg, err := cs.SignalFn(parts[1], parts[2])
		if err != nil {
			return fmt.Sprintf("error: %v", err)
		}
		return msg

	case "reload":
		if cs.ReloadFn == nil {
			return "error: reload not supported"
		}
		msg, err := cs.ReloadFn()
		if err != nil {
			return fmt.Sprintf("error: %v", err)
		}
		return msg

	default:
		return fmt.Sprintf("error: unknown command %q (try: start, stop, restart, status, signal, logs, reload)", cmd)
	}
}

func (cs *Server) handleLogs(conn net.Conn, parts []string) {
	if len(parts) < 2 {
		_ = conn.SetWriteDeadline(time.Now().Add(connWriteTimeout))
		fmt.Fprintf(conn, "error: logs requires a service name\n")
		return
	}
	name := parts[1]
	follow := len(parts) >= 3 && parts[2] == "-f"

	if cs.LogsFn == nil {
		_ = conn.SetWriteDeadline(time.Now().Add(connWriteTimeout))
		fmt.Fprintf(conn, "error: logs not supported\n")
		return
	}

	recent, ch, unsub, err := cs.LogsFn(name, follow)
	if err != nil {
		_ = conn.SetWriteDeadline(time.Now().Add(connWriteTimeout))
		fmt.Fprintf(conn, "error: %v\n", err)
		return
	}
	if unsub != nil {
		defer unsub()
	}

	for _, line := range recent {
		_ = conn.SetWriteDeadline(time.Now().Add(connWriteTimeout))
		if _, err := conn.Write(line); err != nil {
			return
		}
	}

	if !follow || ch == nil {
		return
	}

	// Stream new lines until:
	//   - the subscription channel closes (the service removed its writer),
	//   - the client disconnects (surfaces as a Write error),
	//   - the server is shutting down (cs.done closed by Stop), or
	//   - the session has sat idle longer than streamIdleTimeout.
	// A per-write deadline separately prevents a slow reader from stalling
	// an in-flight Write.
	idle := time.NewTimer(streamIdleTimeout)
	defer idle.Stop()
	for {
		select {
		case line, ok := <-ch:
			if !ok {
				return
			}
			_ = conn.SetWriteDeadline(time.Now().Add(connWriteTimeout))
			if _, err := conn.Write(line); err != nil {
				return
			}
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(streamIdleTimeout)
		case <-idle.C:
			return
		case <-cs.done:
			return
		}
	}
}

// Stop shuts down the server and removes the socket file. Blocks until all
// in-flight handleConn goroutines have returned, so no callbacks (StartFn,
// RestartFn, ...) fire after Stop() returns; otherwise a late RestartFn could
// panic sending on an already-closed restartCh.
func (cs *Server) Stop() {
	cs.mu.Lock()
	alreadyClosed := cs.closed
	cs.closed = true
	cs.mu.Unlock()
	// Signal streaming handlers to return; guard against a double Stop()
	// double-closing the channel.
	if !alreadyClosed && cs.done != nil {
		close(cs.done)
	}
	if cs.listener != nil {
		_ = cs.listener.Close()
	}
	// Closing the listener wakes Accept(); wait for handlers before the caller
	// tears down shared state.
	cs.handlersWg.Wait()
	_ = os.Remove(cs.SocketPath)
}
