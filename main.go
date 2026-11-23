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
	flag.Parse()
	argv := flag.Args()
	if *cachePath == "" || len(argv) == 0 {
		fatal("usage: mcp-lazy --cache <file> [--refresh] -- <cmd> [args...]")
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
	serve(c)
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

func serve(c *cache) {
	out := &output{w: os.Stdout}
	in := bufio.NewReader(os.Stdin)
	var initMsg map[string]any
	initialized := false
	for {
		line, err := in.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var m message
			if json.Unmarshal(line, &m) != nil {
				fatal("unparseable message: %s", line)
			}
			switch {
			case m.Method == "initialize":
				json.Unmarshal(line, &initMsg)
				out.reply(m.ID, c.Initialize)
			case m.Method == "notifications/initialized":
				initialized = true
			case m.Method == "tools/list":
				out.reply(m.ID, c.Tools)
			case m.Method == "ping":
				out.reply(m.ID, json.RawMessage(`{}`))
			case m.ID == nil:
			default:
				if initMsg == nil || !initialized {
					fatal("%q arrived before the handshake finished", m.Method)
				}
				proxy(c, out, in, initMsg, line)
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func proxy(c *cache, out *output, in *bufio.Reader, initMsg map[string]any, first []byte) {
	cmd := exec.Command(c.Argv[0], c.Argv[1:]...)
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
	params, _ := initMsg["params"].(map[string]any)
	params["protocolVersion"] = protocolVersion
	if _, err := call(cin, r, "initialize", params); err != nil {
		fatal("server handshake: %v", err)
	}
	if err := write(cin, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		fatal("%v", err)
	}
	done := make(chan struct{})
	go func() {
		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 0 {
				out.line(line)
			}
			if err != nil {
				close(done)
				return
			}
		}
	}()
	if !bytes.HasSuffix(first, []byte("\n")) {
		first = append(first, '\n')
	}
	if _, err := cin.Write(first); err != nil {
		fatal("%v", err)
	}
	go func() {
		io.Copy(cin, in)
		cin.Close()
	}()
	<-done
	if err := cmd.Wait(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			os.Exit(ee.ExitCode())
		}
		fatal("%v", err)
	}
}
