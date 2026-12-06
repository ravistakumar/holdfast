// Command holdfast is the Holdfast server and its command-line client.
//
//	holdfast serve                          run the server (HTTP API and MCP)
//	holdfast <operation> [--field value]    call an operation
//	holdfast ops                            list the operations
//	holdfast mcp --url URL | --data DIR     serve MCP over stdio
//	holdfast healthcheck                    exit 0 if the server is up
//
// The operation commands are not written by hand: each one's flags come from
// the same schema that defines its HTTP endpoint and its MCP tool, so the
// three cannot drift apart.
package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime/debug"
	"strings"

	"github.com/ravistakumar/holdfast/api"
	"github.com/ravistakumar/holdfast/engine"
)

// version is set at build time: go build -ldflags "-X main.version=1.2.3".
var version = "dev"

// defaultURL is where commands look for a server when told nothing else.
const defaultURL = "http://localhost:4653"

func main() {
	c := &cli{env: os.Getenv, stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr}
	os.Exit(c.run(os.Args[1:]))
}

// cli is one invocation of the command. Everything it touches outside the
// process is a field, so tests can run whole commands in memory.
type cli struct {
	env    func(string) string
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	// http is used for requests to a server. Nil means the default client.
	http *http.Client
}

const usage = `Holdfast: durable memory and state for long-running AI agents.

Usage:
  holdfast serve                         run the server (HTTP API and MCP endpoint)
  holdfast <operation> [--field value]   call an operation, for example
                                           holdfast memory_add --content "Ada prefers Go"
                                           holdfast memory_search --query "what does Ada like?"
  holdfast ops                           list every operation
  holdfast mcp                           serve MCP over stdio, for clients that launch a command
  holdfast healthcheck                   exit 0 if the server is up
  holdfast version                       print the version

Run "holdfast <command> --help" for the flags of a command.

Operation commands call the server at $HOLDFAST_URL (default ` + defaultURL + `).
Give --data DIR to open a data directory directly instead; no server is needed
then, but only one process can have a data directory open at a time.
`

// Exit codes.
const (
	exitOK     = 0
	exitFailed = 1 // the command ran and failed
	exitUsage  = 2 // the command line was wrong
)

func (c *cli) run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(c.stderr, usage)
		return exitUsage
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "serve":
		return c.serve(rest)
	case "mcp":
		return c.mcp(rest)
	case "ops":
		return c.ops(rest)
	case "healthcheck":
		return c.healthcheck(rest)
	case "version", "--version", "-v":
		fmt.Fprintln(c.stdout, "holdfast", buildVersion())
		return exitOK
	case "help", "--help", "-h":
		if len(rest) > 0 {
			return c.run([]string{rest[0], "--help"})
		}
		fmt.Fprint(c.stdout, usage)
		return exitOK
	}

	// Anything else is an operation. The registry needs no engine to describe
	// itself, so this works without a server or a data directory.
	registry := api.New(nil, api.Options{})
	name := strings.ReplaceAll(cmd, "-", "_")
	if op := registry.Lookup(name); op != nil {
		return c.operation(op, rest)
	}
	// Reuse the service's own "did you mean" for the error.
	_, err := registry.Call(context.Background(), name, nil)
	fmt.Fprintf(c.stderr, "holdfast: %s\nRun \"holdfast ops\" for the list of operations, or \"holdfast help\".\n", engine.AsError(err).Message)
	return exitUsage
}

// buildVersion reports the version this binary was built from.
func buildVersion() string {
	module := ""
	if info, ok := debug.ReadBuildInfo(); ok {
		module = info.Main.Version
	}
	return versionFrom(version, module)
}

// versionFrom picks the version to report: the one set at build time, else
// the module version that "go install ...@v0.1.0" records, else "dev". The
// leading "v" of a Git tag is dropped, so that a release binary, a "go
// install" of the same tag, the Docker image and the SDKs all say 0.1.0.
func versionFrom(linked, module string) string {
	v := linked
	if v == "dev" && module != "" && module != "(devel)" {
		v = module
	}
	if len(v) > 1 && v[0] == 'v' && v[1] >= '0' && v[1] <= '9' {
		v = v[1:]
	}
	return v
}

// envOr returns an environment variable, or def if it is unset or empty.
func (c *cli) envOr(name, def string) string {
	if v := c.env(name); v != "" {
		return v
	}
	return def
}

// fail reports an error and returns the exit code for a failed command.
func (c *cli) fail(format string, args ...any) int {
	fmt.Fprintf(c.stderr, "holdfast: "+format+"\n", args...)
	return exitFailed
}

// misuse reports a command-line mistake and returns the exit code for it.
func (c *cli) misuse(format string, args ...any) int {
	fmt.Fprintf(c.stderr, "holdfast: "+format+"\n", args...)
	return exitUsage
}

// wantsHelp reports whether the arguments ask for help.
func wantsHelp(args []string) bool {
	for _, a := range args {
		if a == "--help" || a == "-help" || a == "-h" {
			return true
		}
	}
	return false
}

// wrap breaks text into lines of at most width columns, each starting with
// indent.
func wrap(text string, width int, indent string) string {
	var b strings.Builder
	line := indent
	for _, word := range strings.Fields(text) {
		if len(line) > len(indent) && len(line)+1+len(word) > width {
			b.WriteString(line)
			b.WriteByte('\n')
			line = indent
		}
		if len(line) > len(indent) {
			line += " "
		}
		line += word
	}
	b.WriteString(line)
	return b.String()
}
