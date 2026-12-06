package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/ravistakumar/holdfast/api"
	"github.com/ravistakumar/holdfast/client"
	"github.com/ravistakumar/holdfast/engine"
	"github.com/ravistakumar/holdfast/internal/jsonx"
	"github.com/ravistakumar/holdfast/server"
)

// This file turns every operation into a command. The flags of
// `holdfast memory_search` are the fields of the memory_search operation:
//
//	--query "what does Ada like?"   a string field, taken as written
//	--limit 5                       numbers and booleans as written
//	--merge                         a boolean flag alone means true
//	--types a --types b             repeat a flag to build an array
//	--filter '{"project":"atlas"}'  objects (and whole arrays) as JSON
//	--if-version 3                  hyphens and underscores are interchangeable
//
// A few flags are not fields: they say where to send the call.

// reserved are the flags that address the call instead of filling a field.
// A test checks that no operation has a field by one of these names.
var reserved = []string{"url", "api_key", "data", "json", "help"}

// invocation is a parsed operation command line.
type invocation struct {
	args    []byte // the arguments object, as JSON
	url     string // server to call; empty means the default
	dataDir string // open this directory instead of calling a server
	help    bool
}

// parseOperation reads the command line of an operation.
func (c *cli) parseOperation(op *api.Operation, args []string) (*invocation, error) {
	inv := &invocation{}
	fields := map[string]json.RawMessage{}
	lists := map[string][]json.RawMessage{} // arrays being built from repeated flags
	var base *string

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-h" {
			arg = "--help"
		}
		if !strings.HasPrefix(arg, "--") || len(arg) == 2 {
			return nil, fmt.Errorf("unexpected argument %q: every value belongs to a flag, as in --content \"some text\" (quote values that contain spaces)", arg)
		}
		flagName, value, inline := strings.Cut(arg[2:], "=")
		name := strings.ReplaceAll(flagName, "-", "_")
		// next returns the flag's value: after "=", or the following argument.
		next := func() (string, error) {
			if inline {
				return value, nil
			}
			if i+1 >= len(args) {
				return "", fmt.Errorf("--%s needs a value", flagName)
			}
			i++
			return args[i], nil
		}

		switch name {
		case "help":
			inv.help = true
			continue
		case "api_key":
			return nil, fmt.Errorf("there is no --api-key flag: a key on the command line can be read by every user of this machine. Set HOLDFAST_API_KEY in the environment instead")
		case "url", "data", "json":
			v, err := next()
			if err != nil {
				return nil, err
			}
			switch name {
			case "url":
				inv.url = v
			case "data":
				inv.dataDir = v
			case "json":
				base = &v
			}
			continue
		}

		schema := op.Input.Property(name)
		if schema == nil {
			return nil, unknownFlag(op, flagName)
		}
		if schema.Type == "boolean" {
			// A boolean flag alone means true; "true" or "false" may follow.
			v := "true"
			if inline {
				v = value
			} else if i+1 < len(args) && (args[i+1] == "true" || args[i+1] == "false") {
				i++
				v = args[i]
			}
			b, err := strconv.ParseBool(v)
			if err != nil {
				return nil, fmt.Errorf("--%s is a boolean: use --%s, --%s=true or --%s=false", flagName, flagName, flagName, flagName)
			}
			fields[name] = json.RawMessage(strconv.FormatBool(b))
			continue
		}
		v, err := next()
		if err != nil {
			return nil, err
		}
		if schema.Type == "array" {
			if trimmed := strings.TrimSpace(v); strings.HasPrefix(trimmed, "[") {
				var whole []json.RawMessage
				if json.Unmarshal([]byte(trimmed), &whole) != nil {
					return nil, fmt.Errorf("--%s looks like a JSON array but is not valid JSON: %s", flagName, v)
				}
				lists[name] = whole
			} else {
				item, err := convert(flagName, schema.Items, v)
				if err != nil {
					return nil, err
				}
				lists[name] = append(lists[name], item)
			}
			continue
		}
		if fields[name], err = convert(flagName, schema, v); err != nil {
			return nil, err
		}
	}
	if inv.help {
		return inv, nil
	}

	// --json supplies the whole arguments object; flags then override its fields.
	merged := map[string]json.RawMessage{}
	if base != nil {
		text := []byte(*base)
		if *base == "-" {
			var err error
			if text, err = io.ReadAll(io.LimitReader(c.stdin, 64<<20)); err != nil {
				return nil, fmt.Errorf("reading arguments from standard input: %v", err)
			}
		}
		if err := json.Unmarshal(text, &merged); err != nil || merged == nil {
			return nil, fmt.Errorf("--json must be a JSON object, for example --json '{\"query\": \"...\"}'")
		}
	}
	for name, v := range fields {
		merged[name] = v
	}
	for name, items := range lists {
		list, err := jsonx.Marshal(items)
		if err != nil {
			return nil, err
		}
		merged[name] = list
	}
	// Write the fields in the operation's own order, so that what is sent
	// reads the way the documentation does.
	var buf bytes.Buffer
	buf.WriteByte('{')
	write := func(name string, v json.RawMessage) {
		if buf.Len() > 1 {
			buf.WriteByte(',')
		}
		key, _ := jsonx.Marshal(name)
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(v)
	}
	for _, p := range op.Input.Properties {
		if v, ok := merged[p.Name]; ok {
			write(p.Name, v)
			delete(merged, p.Name)
		}
	}
	for _, name := range sortedKeys(merged) { // unknown fields from --json: let the server explain
		write(name, merged[name])
	}
	buf.WriteByte('}')
	inv.args = buf.Bytes()
	return inv, nil
}

func sortedKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ { // few keys; insertion sort keeps this dependency-free and obvious
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// convert turns the text of a flag's value into JSON of the field's type.
func convert(flagName string, schema *api.Schema, v string) (json.RawMessage, error) {
	switch schema.Type {
	case "string":
		return jsonx.Marshal(v)
	case "integer":
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			return json.RawMessage(strconv.FormatInt(n, 10)), nil
		}
		if n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64); err == nil {
			return json.RawMessage(strconv.FormatUint(n, 10)), nil
		}
		return nil, fmt.Errorf("--%s needs a whole number, not %q", flagName, v)
	case "number":
		n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, fmt.Errorf("--%s needs a number, not %q", flagName, v)
		}
		return jsonx.Marshal(n)
	case "boolean":
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return nil, fmt.Errorf("--%s needs true or false, not %q", flagName, v)
		}
		return json.RawMessage(strconv.FormatBool(b)), nil
	case "object":
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(v), &obj); err != nil || obj == nil {
			return nil, fmt.Errorf("--%s needs a JSON object%s, not %q", flagName, shape(schema), v)
		}
		return json.RawMessage(strings.TrimSpace(v)), nil
	case "array":
		var list []json.RawMessage
		if err := json.Unmarshal([]byte(v), &list); err != nil {
			return nil, fmt.Errorf("--%s needs a JSON array, not %q", flagName, v)
		}
		return json.RawMessage(strings.TrimSpace(v)), nil
	}
	// Any JSON value: JSON if it parses as JSON, otherwise the text itself.
	if trimmed := strings.TrimSpace(v); json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed), nil
	}
	return jsonx.Marshal(v)
}

// shape describes the fields of an object schema, for help and error text.
func shape(schema *api.Schema) string {
	if len(schema.Properties) == 0 {
		return ""
	}
	names := make([]string, len(schema.Properties))
	for i, p := range schema.Properties {
		names[i] = p.Name
	}
	return " with fields " + strings.Join(names, ", ")
}

func unknownFlag(op *api.Operation, flagName string) error {
	// The service already knows how to suggest the field that was meant.
	probe, _ := jsonx.Marshal(map[string]any{strings.ReplaceAll(flagName, "-", "_"): nil})
	_, err := api.New(nil, api.Options{}).Call(context.Background(), op.Name, probe)
	msg := engine.AsError(err).Message
	if i := strings.Index(msg, "Valid fields"); i >= 0 {
		msg = strings.TrimRight(msg[:i], ". ")
	}
	return fmt.Errorf("%s has no flag --%s (%s). Run \"holdfast %s --help\" for its flags", op.Name, flagName, msg, op.Name)
}

// operation runs one operation command.
func (c *cli) operation(op *api.Operation, args []string) int {
	inv, err := c.parseOperation(op, args)
	if err != nil {
		return c.misuse("%v", err)
	}
	if inv.help {
		c.operationHelp(op)
		return exitOK
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var out []byte
	if inv.dataDir != "" {
		if inv.url != "" {
			return c.misuse("give --url or --data, not both")
		}
		out, err = c.callEmbedded(ctx, op, inv)
	} else {
		cl := &client.Client{
			BaseURL: firstNonEmpty(inv.url, c.env("HOLDFAST_URL"), defaultURL),
			APIKey:  c.env("HOLDFAST_API_KEY"),
			HTTP:    c.http,
		}
		var raw json.RawMessage
		if err = cl.Call(ctx, op.Name, json.RawMessage(inv.args), &raw); err == nil {
			var buf bytes.Buffer
			if err = json.Indent(&buf, raw, "", "  "); err == nil {
				out = buf.Bytes()
			}
		}
	}
	if err != nil {
		// Errors keep the API's shape, on stderr, so scripts and agents can
		// read a failure the same way wherever it came from.
		body, _ := jsonx.MarshalIndent(server.Envelope{Error: engine.AsError(err)})
		fmt.Fprintf(c.stderr, "%s\n", body)
		return exitFailed
	}
	fmt.Fprintf(c.stdout, "%s\n", out)
	return exitOK
}

// callEmbedded runs an operation against a data directory opened in this
// process.
func (c *cli) callEmbedded(ctx context.Context, op *api.Operation, inv *invocation) ([]byte, error) {
	s := c.envSettings(inv.dataDir)
	eng, err := c.open(s, slog.New(slog.NewTextHandler(c.stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	if err != nil {
		return nil, err
	}
	defer eng.Close()
	result, err := api.New(eng, api.Options{DefaultNamespace: s.namespace}).Call(ctx, op.Name, inv.args)
	if err != nil {
		return nil, err
	}
	out, err := jsonx.MarshalIndent(result)
	if err != nil {
		return nil, err
	}
	// Close explicitly so that a failure to flush is reported, not swallowed
	// by the deferred call.
	return out, eng.Close()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// flagOf is the command-line spelling of a field name.
func flagOf(field string) string { return "--" + strings.ReplaceAll(field, "_", "-") }

// operationHelp prints an operation's documentation as command help.
func (c *cli) operationHelp(op *api.Operation) {
	w := c.stdout
	fmt.Fprintf(w, "holdfast %s [flags]\n\n%s\n", op.Name, wrap(op.Summary, 80, ""))
	if op.Description != "" {
		fmt.Fprintf(w, "\n%s\n", wrap(op.Description, 80, ""))
	}
	required := map[string]bool{}
	for _, name := range op.Input.Required {
		required[name] = true
	}
	if len(op.Input.Properties) == 0 {
		fmt.Fprint(w, "\nThis operation takes no fields.\n")
	} else {
		fmt.Fprint(w, "\nFields:\n")
	}
	for _, p := range op.Input.Properties {
		line := "  " + flagOf(p.Name)
		if p.Schema.Type != "boolean" {
			line += " <" + p.Schema.TypeName() + ">"
		}
		if required[p.Name] {
			line += "  (required)"
		}
		if p.Schema.Default != nil {
			line += fmt.Sprintf("  (default %v)", p.Schema.Default)
		}
		fmt.Fprintln(w, line)
		desc := p.Schema.Description
		switch item := p.Schema.Items; {
		case p.Schema.Type == "object" && len(p.Schema.Properties) > 0:
			desc += " JSON object" + shape(p.Schema) + "."
		case p.Schema.Type == "array" && item != nil && item.Type == "object" && len(item.Properties) > 0:
			desc += " Each item is a JSON object" + shape(item) + "."
		}
		if strings.TrimSpace(desc) != "" {
			fmt.Fprintln(w, wrap(desc, 80, "        "))
		}
	}
	fmt.Fprintf(w, `
Values: text is taken as written; numbers and booleans as written (a boolean
flag alone means true); objects and whole arrays as JSON. Repeat an array flag
to add items.

Where the call goes:
  --url <URL>       server to call (default $HOLDFAST_URL, else %s)
  --data <dir>      open this data directory directly instead of calling a server
  --json <object>   all the arguments as one JSON object ("-" reads it from
                    standard input); flags override its fields
The API key, if the server needs one, is read from $HOLDFAST_API_KEY.

The result is printed as JSON. If the operation fails, the exit status is 1
and the error is printed as {"error": {"code", "message"}} on standard error;
if the command line itself is wrong (an unknown flag, a missing value), the
exit status is 2.
`, defaultURL)
}

const opsHelp = `List Holdfast's operations.

Usage:
  holdfast ops               a summary of every operation
  holdfast ops --json        the operations with their JSON Schemas
  holdfast ops --markdown    the API reference (the source of docs/api.md)
  holdfast ops --sdk <lang>  the generated layer of a client library: python
                             (sdk/python/holdfast/_generated.py) or typescript
                             (sdk/typescript/src/generated.ts)

Run "holdfast <operation> --help" for one operation's fields.
`

func (c *cli) ops(args []string) int {
	fs := flag.NewFlagSet("holdfast ops", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "")
	asMarkdown := fs.Bool("markdown", false, "")
	sdk := fs.String("sdk", "", "")
	if wantsHelp(args) {
		fmt.Fprint(c.stdout, opsHelp)
		return exitOK
	}
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return c.misuse("usage: holdfast ops [--json | --markdown | --sdk python|typescript]")
	}
	registry := api.New(nil, api.Options{})
	switch {
	case *sdk != "":
		source, err := api.SDK(registry, *sdk)
		if err != nil {
			return c.misuse("%v", err)
		}
		fmt.Fprint(c.stdout, source)
	case *asJSON:
		body, err := jsonx.MarshalIndent(map[string]any{"version": buildVersion(), "operations": server.Describe(registry)})
		if err != nil {
			return c.fail("%v", err)
		}
		fmt.Fprintf(c.stdout, "%s\n", body)
	case *asMarkdown:
		fmt.Fprint(c.stdout, api.Markdown(registry))
	default:
		width := 0
		for _, op := range registry.Operations() {
			width = max(width, len(op.Name))
		}
		for _, g := range api.Groups {
			fmt.Fprintf(c.stdout, "%s: %s\n", strings.ToUpper(g.Name), g.About)
			for _, op := range registry.Operations() {
				if op.Group != g.Name {
					continue
				}
				mark := " "
				switch {
				case op.Core:
					mark = "*"
				case op.Admin:
					mark = "!"
				}
				fmt.Fprintf(c.stdout, "  %s %-*s  %s\n", mark, width, op.Name, op.Summary)
			}
			fmt.Fprintln(c.stdout)
		}
		fmt.Fprint(c.stdout, "* offered to agents over MCP by default    ! operator-level (over MCP only with HOLDFAST_MCP_TOOLS=admin)\n"+
			"Run \"holdfast <operation> --help\" for an operation's fields.\n")
	}
	return exitOK
}
