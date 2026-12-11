// mcp-lazy answers an MCP client's initialize and tools/list from a cache and
// starts the real stdio server only when the client first needs it.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

const protocolVersion = "2025-06-18"

type cache struct {
	Argv       []string        `json:"argv"`
	Exe        string          `json:"exe"`
	ExeMtime   int64           `json:"exe_mtime"`
	ExeSize    int64           `json:"exe_size"`
	Initialize json.RawMessage `json:"initialize"`
	Tools      json.RawMessage `json:"tools"`
}

type message struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "mcp-lazy: "+format+"\n", a...)
	os.Exit(1)
}

func main() {
	cachePath := flag.String("cache", "", "cache file")
	refresh := flag.Bool("refresh", false, "rebuild the cache and exit")
	idle := flag.Duration("idle", 0, "stop the server after this long with nothing pending (0: keep it running)")
	flag.Parse()
	argv := flag.Args()
	if *cachePath == "" || len(argv) == 0 {
		fatal("usage: mcp-lazy --cache <file> [--refresh] [--idle <duration>] -- <cmd> [args...]")
	}
	exe, mtime, size, err := identify(argv[0])
	if err != nil {
		fatal("%v", err)
	}
	c, err := load(*cachePath)
	if *refresh || err != nil || !c.matches(argv, exe, mtime, size) {
		c, err = build(argv, exe, mtime, size)
		if err != nil {
			fatal("building cache: %v", err)
		}
		if err := save(*cachePath, c); err != nil {
			fatal("saving cache: %v", err)
		}
	}
	if *refresh {
		return
	}
	serve(c, *idle)
}

func identify(name string) (string, int64, int64, error) {
	p, err := exec.LookPath(name)
	if err != nil {
		return "", 0, 0, err
	}
	p, err = filepath.EvalSymlinks(p)
	if err != nil {
		return "", 0, 0, err
	}
	st, err := os.Stat(p)
	if err != nil {
		return "", 0, 0, err
	}
	return p, st.ModTime().UnixNano(), st.Size(), nil
}

func (c *cache) matches(argv []string, exe string, mtime, size int64) bool {
	if len(c.Argv) != len(argv) || c.Exe != exe || c.ExeMtime != mtime || c.ExeSize != size {
		return false
	}
	for i := range argv {
		if c.Argv[i] != argv[i] {
			return false
		}
	}
	return true
}

func load(path string) (*cache, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c cache
	return &c, json.Unmarshal(b, &c)
}

func save(path string, c *cache) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func build(argv []string, exe string, mtime, size int64) (*cache, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	defer cmd.Wait()
	defer in.Close()
	r := bufio.NewReader(out)
	init, err := call(in, r, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "mcp-lazy", "version": "1"},
	})
	if err != nil {
		return nil, err
	}
	var ir struct {
		ProtocolVersion string                     `json:"protocolVersion"`
		Capabilities    map[string]json.RawMessage `json:"capabilities"`
	}
	if err := json.Unmarshal(init, &ir); err != nil {
		return nil, err
	}
	if ir.ProtocolVersion != protocolVersion {
		return nil, fmt.Errorf("server answered protocol %q, want %q", ir.ProtocolVersion, protocolVersion)
	}
	for k := range ir.Capabilities {
		if k != "tools" {
			return nil, fmt.Errorf("server has capability %q, only tools can be served from cache", k)
		}
	}
	if err := write(in, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		return nil, err
	}
	tools, err := call(in, r, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var tr struct {
		NextCursor string `json:"nextCursor"`
	}
	if err := json.Unmarshal(tools, &tr); err != nil {
		return nil, err
	}
	if tr.NextCursor != "" {
		return nil, errors.New("paginated tools/list is not supported")
	}
	return &cache{Argv: argv, Exe: exe, ExeMtime: mtime, ExeSize: size, Initialize: init, Tools: tools}, nil
}

func call(w io.Writer, r *bufio.Reader, method string, params any) (json.RawMessage, error) {
	id := "mcp-lazy-" + method
	if err := write(w, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	want, _ := json.Marshal(id)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return nil, fmt.Errorf("%s: %w", method, err)
		}
		var m message
		if json.Unmarshal(line, &m) != nil || !bytes.Equal(m.ID, want) || m.Method != "" {
			continue
		}
		if m.Error != nil {
			return nil, fmt.Errorf("%s: %s", method, m.Error)
		}
		return m.Result, nil
	}
}

func write(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

type output struct {
	mu sync.Mutex
	w  io.Writer
}

func (o *output) line(b []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.w.Write(b)
}

func (o *output) reply(id json.RawMessage, result json.RawMessage) {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	o.line(append(b, '\n'))
}

// A session answers initialize, tools/list and ping from the cache and runs the real server only while it is needed:
// it starts on the first other request and, with an idle limit, stops once nothing is pending and nothing has
// happened for that long. The next request starts it again with the client's original handshake.
type session struct {
	c       *cache
	out     *output
	idle    time.Duration
	initMsg map[string]any
	died    chan int

	mu      sync.Mutex
	srv     *server
	pending map[string]bool
	last    time.Time
}

type server struct {
	cmd      *exec.Cmd
	in       io.WriteCloser
	stopping bool
}

func serve(c *cache, idle time.Duration) {
	s := &session{c: c, out: &output{w: os.Stdout}, idle: idle, died: make(chan int, 1), pending: map[string]bool{}}
	lines := make(chan []byte)
	go func() {
		in := bufio.NewReader(os.Stdin)
		for {
			line, err := in.ReadBytes('\n')
			if len(bytes.TrimSpace(line)) > 0 {
				lines <- line
			}
			if err != nil {
				close(lines)
				return
			}
		}
	}()
	var tick <-chan time.Time
	if idle > 0 {
		tick = time.NewTicker(min(idle/4, 15*time.Second)).C
	}
	initialized := false
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				s.stop()
				return
			}
			var m message
			if json.Unmarshal(line, &m) != nil {
				fatal("unparseable message: %s", line)
			}
			switch {
			case m.Method == "initialize":
				json.Unmarshal(line, &s.initMsg)
				s.out.reply(m.ID, c.Initialize)
			case m.Method == "notifications/initialized":
				initialized = true
			case m.Method == "tools/list":
				s.out.reply(m.ID, c.Tools)
			case m.Method == "ping":
				s.out.reply(m.ID, json.RawMessage(`{}`))
			case m.ID == nil || m.Method == "":
				s.forward(line, nil)
			default:
				if s.initMsg == nil || !initialized {
					fatal("%q arrived before the handshake finished", m.Method)
				}
				s.forward(line, m.ID)
			}
		case <-tick:
			s.stopIfIdle()
		case code := <-s.died:
			os.Exit(code)
		}
	}
}

// forward sends a client line to the server. A request (id set) starts the server when it isn't running; a
// notification or a reply to the server is dropped when no server is running to receive it.
func (s *session) forward(line []byte, id json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srv == nil {
		if id == nil {
			return
		}
		s.srv = s.start()
	}
	if id != nil {
		s.pending[string(id)] = true
	}
	s.last = time.Now()
	if !bytes.HasSuffix(line, []byte("\n")) {
		line = append(line, '\n')
	}
	if _, err := s.srv.in.Write(line); err != nil {
		fatal("%v", err)
	}
}

func (s *session) start() *server {
	cmd := exec.Command(s.c.Argv[0], s.c.Argv[1:]...)
	cmd.Stderr = os.Stderr
	cin, err := cmd.StdinPipe()
	if err != nil {
		fatal("%v", err)
	}
	cout, err := cmd.StdoutPipe()
	if err != nil {
		fatal("%v", err)
	}
	if err := cmd.Start(); err != nil {
		fatal("starting server: %v", err)
	}
	r := bufio.NewReader(cout)
	params, _ := s.initMsg["params"].(map[string]any)
	params["protocolVersion"] = protocolVersion
	if _, err := call(cin, r, "initialize", params); err != nil {
		fatal("server handshake: %v", err)
	}
	if err := write(cin, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		fatal("%v", err)
	}
	srv := &server{cmd: cmd, in: cin}
	go s.relay(srv, r)
	return srv
}

// relay copies the server's output to the client, clearing each request it answers. If the server exits on its own,
// mcp-lazy exits with its code, as the client would see a server that died.
func (s *session) relay(srv *server, r *bufio.Reader) {
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var m message
			if json.Unmarshal(line, &m) == nil && m.Method == "" && m.ID != nil {
				s.mu.Lock()
				delete(s.pending, string(m.ID))
				s.last = time.Now()
				s.mu.Unlock()
			}
			s.out.line(line)
		}
		if err != nil {
			break
		}
	}
	err := srv.cmd.Wait()
	s.mu.Lock()
	stopping := srv.stopping
	s.mu.Unlock()
	if stopping {
		return
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		s.died <- ee.ExitCode()
		return
	}
	if err != nil {
		fatal("%v", err)
	}
	s.died <- 0
}

func (s *session) stopIfIdle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srv != nil && len(s.pending) == 0 && time.Since(s.last) >= s.idle {
		s.stopLocked()
	}
}

func (s *session) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srv != nil {
		s.stopLocked()
	}
}

// stopLocked closes the server's stdin, which is how MCP asks a stdio server to exit, and kills it if it hasn't
// after five seconds.
func (s *session) stopLocked() {
	srv := s.srv
	s.srv = nil
	srv.stopping = true
	srv.in.Close()
	proc := srv.cmd.Process
	time.AfterFunc(5*time.Second, func() { proc.Kill() })
}
