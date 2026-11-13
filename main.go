// mcp-lazy wraps a stdio MCP server.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
)

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "mcp-lazy: "+format+"\n", a...)
	os.Exit(1)
}

func main() {
	flag.Parse()
	argv := flag.Args()
	if len(argv) == 0 {
		fatal("usage: mcp-lazy -- <cmd> [args...]")
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fatal("%v", err)
	}
}
