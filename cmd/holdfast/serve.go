package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ravistakumar/holdfast/api"
	"github.com/ravistakumar/holdfast/client"
	"github.com/ravistakumar/holdfast/embed"
	"github.com/ravistakumar/holdfast/engine"
	"github.com/ravistakumar/holdfast/mcp"
	"github.com/ravistakumar/holdfast/server"
)

// settings say how to open a data directory. serve, mcp and the operation
// commands share them, so a directory behaves the same however it is opened.
type settings struct {
	dataDir   string
	namespace string // default namespace; empty means "default"
	fsync     string
	embedder  embed.Config
	dims      string // embedder.Dims as given, validated in open

	snapshotEvery string // records between snapshots, or "off"
	retainFor     string // "all" or a duration
	retainRecords string // "all" or a count
	vectorIndex   string // "auto" or "exact"
	maxNamespaces string // "none" or a count
}

// engineFlags registers the flags behind settings. Each defaults to its
// environment variable, so a flag is only needed to override the environment.
func (c *cli) engineFlags(fs *flag.FlagSet, s *settings, defaultDir string) {
	fs.StringVar(&s.dataDir, "data", c.envOr("HOLDFAST_DATA_DIR", defaultDir), "data `directory` ($HOLDFAST_DATA_DIR)")
	fs.StringVar(&s.namespace, "namespace", c.env("HOLDFAST_NAMESPACE"), "`namespace` used by requests that name none ($HOLDFAST_NAMESPACE, default \"default\")")
	fs.StringVar(&s.fsync, "fsync", c.envOr("HOLDFAST_FSYNC", "always"), "when writes are forced to disk: always, interval or never ($HOLDFAST_FSYNC)")
	fs.StringVar(&s.embedder.Provider, "embedder", c.envOr("HOLDFAST_EMBEDDER", "hash"), "how text becomes vectors: hash, openai or none ($HOLDFAST_EMBEDDER)")
	fs.StringVar(&s.embedder.URL, "embedder-url", c.env("HOLDFAST_EMBEDDER_URL"), "base `URL` of an OpenAI-compatible embeddings API ($HOLDFAST_EMBEDDER_URL)")
	fs.StringVar(&s.embedder.Model, "embedder-model", c.env("HOLDFAST_EMBEDDER_MODEL"), "embedding `model` ($HOLDFAST_EMBEDDER_MODEL)")
	fs.StringVar(&s.dims, "embedder-dims", c.env("HOLDFAST_EMBEDDER_DIMS"), "embedding vector `size` ($HOLDFAST_EMBEDDER_DIMS)")
	fs.StringVar(&s.snapshotEvery, "snapshot-every", c.envOr("HOLDFAST_SNAPSHOT_EVERY", "10000"), "write a snapshot of a namespace every this many `records`, so that opening it replays only what came after; off to disable ($HOLDFAST_SNAPSHOT_EVERY)")
	fs.StringVar(&s.retainFor, "retain-for", c.envOr("HOLDFAST_RETAIN_FOR", "all"), "keep history readable (time travel, log_read) for this `duration`, such as 720h or 30d, and delete older log files; all keeps everything ($HOLDFAST_RETAIN_FOR)")
	fs.StringVar(&s.vectorIndex, "vector-index", c.envOr("HOLDFAST_VECTOR_INDEX", "auto"), "auto reads only the clusters of vectors that can hold the nearest ones once a namespace has 20,000 vectors; exact always scans every vector ($HOLDFAST_VECTOR_INDEX)")
	fs.StringVar(&s.maxNamespaces, "max-namespaces", c.envOr("HOLDFAST_MAX_NAMESPACES", strconv.Itoa(defaultMaxNamespaces)), "refuse to create a namespace once the data directory holds this many `namespaces`; existing ones keep working; none for no limit ($HOLDFAST_MAX_NAMESPACES)")
	fs.StringVar(&s.retainRecords, "retain-records", c.envOr("HOLDFAST_RETAIN_RECORDS", "all"), "keep at least this many of each namespace's latest `records` readable, and delete older log files; all keeps everything ($HOLDFAST_RETAIN_RECORDS)")
}

// defaultMaxNamespaces bounds how many namespaces a server creates unless told
// otherwise. Each one in use holds an open file and its state in memory, so
// without a bound any client with a key could exhaust either.
const defaultMaxNamespaces = 10000

// parseMaxNamespaces reads --max-namespaces: 0 means no limit.
func parseMaxNamespaces(v string) (int, error) {
	v = strings.TrimSpace(v)
	if strings.EqualFold(v, "none") {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("--max-namespaces ($HOLDFAST_MAX_NAMESPACES) must be a positive number of namespaces or none, not %q", v)
	}
	return n, nil
}

// parseRetention reads the snapshot and retention settings.
func parseRetention(s settings) (every int, retainFor time.Duration, retainRecords uint64, err error) {
	switch v := strings.TrimSpace(s.snapshotEvery); strings.ToLower(v) {
	case "off", "0", "none":
		every = -1
	default:
		if every, err = strconv.Atoi(v); err != nil || every <= 0 {
			return 0, 0, 0, fmt.Errorf("--snapshot-every ($HOLDFAST_SNAPSHOT_EVERY) must be a positive number of records or off, not %q", s.snapshotEvery)
		}
	}
	if v := strings.TrimSpace(s.retainFor); !strings.EqualFold(v, "all") && v != "" {
		if days, ok := strings.CutSuffix(v, "d"); ok {
			var n int
			if n, err = strconv.Atoi(days); err == nil {
				retainFor = time.Duration(n) * 24 * time.Hour
			}
		} else {
			retainFor, err = time.ParseDuration(v)
		}
		if err != nil || retainFor <= 0 {
			return 0, 0, 0, fmt.Errorf("--retain-for ($HOLDFAST_RETAIN_FOR) must be all or a positive duration such as 720h or 30d, not %q", s.retainFor)
		}
	}
	if v := strings.TrimSpace(s.retainRecords); !strings.EqualFold(v, "all") && v != "" {
		if retainRecords, err = strconv.ParseUint(v, 10, 64); err != nil || retainRecords == 0 {
			return 0, 0, 0, fmt.Errorf("--retain-records ($HOLDFAST_RETAIN_RECORDS) must be all or a positive number of records, not %q", s.retainRecords)
		}
	}
	if every < 0 && (retainFor > 0 || retainRecords > 0) {
		return 0, 0, 0, errors.New("--retain-for and --retain-records need snapshots: compaction keeps a snapshot in place of the history it deletes. Remove --snapshot-every off")
	}
	return every, retainFor, retainRecords, nil
}

// envSettings returns the settings the environment alone describes.
func (c *cli) envSettings(dataDir string) settings {
	var s settings
	c.engineFlags(flag.NewFlagSet("", flag.ContinueOnError), &s, "")
	s.dataDir = dataDir
	return s
}

// open opens the data directory the settings describe. A setting that is
// not valid is reported as invalid_argument: it is the caller's to fix, not
// a fault in Holdfast.
func (c *cli) open(s settings, logger *slog.Logger) (*engine.Engine, error) {
	opts, err := c.engineOptions(s, logger)
	if err != nil {
		if engine.CodeOf(err) == "" || engine.CodeOf(err) == engine.CodeInternal {
			err = engine.Errorf(engine.CodeInvalidArgument, "%v", err)
		}
		return nil, err
	}
	return engine.Open(opts)
}

// engineOptions checks the settings and turns them into engine options.
func (c *cli) engineOptions(s settings, logger *slog.Logger) (engine.Options, error) {
	var none engine.Options
	if s.dataDir == "" {
		return none, errors.New("no data directory: pass --data or set HOLDFAST_DATA_DIR")
	}
	if s.namespace != "" {
		if err := engine.ValidateNamespace(s.namespace); err != nil {
			return none, err
		}
	}
	sync, err := engine.ParseSyncPolicy(s.fsync)
	if err != nil {
		return none, fmt.Errorf("--fsync ($HOLDFAST_FSYNC): %v", err)
	}
	cfg := s.embedder
	// The embedder's API key is a secret, so it is read from the environment
	// only: a flag would put it in the process list.
	cfg.APIKey = c.env("HOLDFAST_EMBEDDER_API_KEY")
	if s.dims != "" {
		if cfg.Dims, err = strconv.Atoi(s.dims); err != nil || cfg.Dims <= 0 {
			return none, fmt.Errorf("--embedder-dims ($HOLDFAST_EMBEDDER_DIMS) must be a positive integer, not %q", s.dims)
		}
	}
	every, retainFor, retainRecords, err := parseRetention(s)
	if err != nil {
		return none, err
	}
	var exact bool
	switch strings.ToLower(strings.TrimSpace(s.vectorIndex)) {
	case "", "auto":
	case "exact":
		exact = true
	default:
		return none, fmt.Errorf("--vector-index ($HOLDFAST_VECTOR_INDEX) must be auto or exact, not %q", s.vectorIndex)
	}
	maxNamespaces, err := parseMaxNamespaces(s.maxNamespaces)
	if err != nil {
		return none, err
	}
	embedder, err := embed.New(cfg)
	if err != nil {
		return none, fmt.Errorf("--embedder ($HOLDFAST_EMBEDDER): %v", err)
	}
	return engine.Options{
		Dir: s.dataDir, Embedder: embedder, Sync: sync, Logger: logger,
		SnapshotEvery: every, RetainFor: retainFor, RetainRecords: retainRecords,
		ExactVectorSearch: exact, MaxNamespaces: maxNamespaces,
	}, nil
}

// logger builds the process logger. Logs go to stderr: stdout belongs to
// command output and, under `holdfast mcp`, to the protocol.
func (c *cli) logger(level, format string) (*slog.Logger, error) {
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("log level %q is not valid; use debug, info, warn or error", level)
	}
	opts := &slog.HandlerOptions{Level: lvl}
	switch strings.ToLower(format) {
	case "", "text":
		return slog.New(slog.NewTextHandler(c.stderr, opts)), nil
	case "json":
		return slog.New(slog.NewJSONHandler(c.stderr, opts)), nil
	}
	return nil, fmt.Errorf("log format %q is not valid; use text or json", format)
}

// serveConfig is everything `holdfast serve` can be told.
type serveConfig struct {
	settings
	addr           string
	mcpTools       string
	allowedOrigins string
	logLevel       string
	logFormat      string
}

// app is a running Holdfast: an engine with the HTTP stack on top.
type app struct {
	eng      *engine.Engine
	handler  http.Handler
	embedder string // the embedder's ID, or "none"
	secured  bool   // API keys are required
}

// build assembles the server. It is separate from serve so that the assembly
// can be tested without listening on a port.
func (c *cli) build(cfg serveConfig, logger *slog.Logger) (*app, error) {
	// Check the cheap things before opening (and locking) the data directory.
	auth, err := server.ParseKeys(c.env("HOLDFAST_API_KEYS"))
	if err != nil {
		return nil, fmt.Errorf("HOLDFAST_API_KEYS: %w", err)
	}
	if cfg.mcpTools != mcp.ToolsCore && cfg.mcpTools != mcp.ToolsAll && cfg.mcpTools != mcp.ToolsAdmin {
		return nil, fmt.Errorf("MCP tool set %q is not valid; use core, all or admin", cfg.mcpTools)
	}
	eng, err := c.open(cfg.settings, logger)
	if err != nil {
		return nil, err
	}
	metrics := server.NewMetrics(buildVersion())
	svc := api.New(eng, api.Options{DefaultNamespace: cfg.namespace, Meters: []api.Meter{metrics}})
	mcpServer, err := mcp.New(mcp.Options{Service: svc, Version: buildVersion(), Tools: cfg.mcpTools, Logger: logger})
	if err != nil {
		eng.Close()
		return nil, err
	}
	a := &app{eng: eng, embedder: "none", secured: auth != nil}
	if e := eng.Embedder(); e != nil {
		a.embedder = e.ID()
	}
	a.handler = server.New(server.Options{
		Service:        svc,
		Authenticator:  auth,
		MCP:            mcpServer,
		Metrics:        metrics,
		AllowedOrigins: strings.Split(cfg.allowedOrigins, ","),
		Version:        buildVersion(),
		Logger:         logger,
	})
	return a, nil
}

const serveHelp = `Run the Holdfast server: the HTTP API at /v1, the MCP endpoint at /mcp, health
checks at /healthz and /readyz, and Prometheus metrics at /metrics.

Usage: holdfast serve [flags]

Every flag defaults to the environment variable named in its description.
Two settings are secrets and are read from the environment only:

  HOLDFAST_API_KEYS          require an API key on every request. One key, or
                             several as name:key,name:key. The name appears in
                             logs and as the author of each change.
  HOLDFAST_EMBEDDER_API_KEY  API key for the embeddings service, if it needs one.

Flags:
`

func (c *cli) serve(args []string) int {
	fs := flag.NewFlagSet("holdfast serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var cfg serveConfig
	fs.StringVar(&cfg.addr, "addr", c.envOr("HOLDFAST_ADDR", "127.0.0.1:4653"), "`address` to listen on ($HOLDFAST_ADDR)")
	c.engineFlags(fs, &cfg.settings, "./holdfast-data")
	fs.StringVar(&cfg.mcpTools, "mcp-tools", c.envOr("HOLDFAST_MCP_TOOLS", mcp.ToolsCore), "largest tool set offered at /mcp: core, all or admin; a connection can ask for less with ?tools= ($HOLDFAST_MCP_TOOLS)")
	fs.StringVar(&cfg.allowedOrigins, "allowed-origins", c.env("HOLDFAST_ALLOWED_ORIGINS"), "comma-separated web `origins` whose pages may call the server from a browser ($HOLDFAST_ALLOWED_ORIGINS)")
	fs.StringVar(&cfg.logLevel, "log-level", c.envOr("HOLDFAST_LOG_LEVEL", "info"), "debug, info, warn or error ($HOLDFAST_LOG_LEVEL)")
	fs.StringVar(&cfg.logFormat, "log-format", c.envOr("HOLDFAST_LOG_FORMAT", "text"), "text or json ($HOLDFAST_LOG_FORMAT)")
	if wantsHelp(args) {
		fmt.Fprint(c.stdout, serveHelp)
		fs.SetOutput(c.stdout)
		fs.PrintDefaults()
		return exitOK
	}
	if err := fs.Parse(args); err != nil {
		return c.misuse("%v\nRun \"holdfast serve --help\" for the flags.", err)
	}
	if fs.NArg() > 0 {
		return c.misuse("serve takes flags only; unexpected argument %q", fs.Arg(0))
	}
	logger, err := c.logger(cfg.logLevel, cfg.logFormat)
	if err != nil {
		return c.misuse("%v", err)
	}
	a, err := c.build(cfg, logger)
	if err != nil {
		return c.fail("%v", err)
	}
	defer a.eng.Close()

	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		return c.fail("cannot listen on %s: %v", cfg.addr, err)
	}
	httpServer := &http.Server{
		Handler:           a.handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       time.Minute,
		IdleTimeout:       2 * time.Minute,
		// No WriteTimeout: re-embedding a large namespace is one long request.
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	served := make(chan error, 1)
	go func() { served <- httpServer.Serve(ln) }()

	base := "http://" + ln.Addr().String()
	logger.Info("holdfast is listening", "version", buildVersion(), "api", base+"/v1", "mcp", base+"/mcp",
		"data", cfg.dataDir, "embedder", a.embedder, "api_keys", a.secured)
	if !a.secured {
		msg := "no API keys are set, so every caller is trusted; that is fine while only this machine can reach the port"
		if exposed(cfg.addr) {
			// Inside a container this is normal: the address is the
			// container's, and what matters is how the port is published.
			logger.Warn(msg+". This address accepts connections from other machines: set HOLDFAST_API_KEYS unless the port is published to localhost only", "addr", cfg.addr)
		} else {
			logger.Info(msg)
		}
	}

	select {
	case err := <-served:
		return c.fail("the server stopped: %v", err)
	case <-ctx.Done():
	}
	stop() // a second signal now ends the process at once
	logger.Info("shutting down")
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdown); err != nil {
		logger.Warn("requests were still running at shutdown", "error", err)
	}
	if err := a.eng.Close(); err != nil {
		return c.fail("closing the data directory: %v", err)
	}
	return exitOK
}

// exposed reports whether a listen address accepts connections from other
// machines.
func exposed(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return true
	}
	if host == "localhost" {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}

const mcpHelp = `Serve the Model Context Protocol over stdio, for MCP clients that launch a
command. (Clients that speak HTTP can connect to a running server's /mcp
endpoint directly and do not need this.)

Usage:
  holdfast mcp --url URL     relay to a running Holdfast server. Any number of
                             clients can share one server this way.
  holdfast mcp --data DIR    open a data directory directly. No server is
                             needed, but only one process can have a data
                             directory open at a time.

With neither flag, $HOLDFAST_URL selects the first form and $HOLDFAST_DATA_DIR
the second. The API key for --url is read from $HOLDFAST_API_KEY.

Flags:
`

func (c *cli) mcp(args []string) int {
	fs := flag.NewFlagSet("holdfast mcp", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var s settings
	c.engineFlags(fs, &s, "")
	serverURL := fs.String("url", "", "`URL` of a running Holdfast server to relay to ($HOLDFAST_URL)")
	tools := fs.String("tools", "", "tools to offer: core, all or admin. With --url, no more than that server allows; with --data, $HOLDFAST_MCP_TOOLS or core if not given")
	if wantsHelp(args) {
		fmt.Fprint(c.stdout, mcpHelp)
		fs.SetOutput(c.stdout)
		fs.PrintDefaults()
		return exitOK
	}
	if err := fs.Parse(args); err != nil {
		return c.misuse("%v\nRun \"holdfast mcp --help\" for the flags.", err)
	}
	if fs.NArg() > 0 {
		return c.misuse("mcp takes flags only; unexpected argument %q", fs.Arg(0))
	}
	// A flag on the command line outranks the environment.
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	switch {
	case given["url"] && given["data"]:
		return c.misuse("give --url or --data, not both")
	case given["url"]:
		s.dataDir = ""
	case given["data"]:
		*serverURL = ""
	case c.env("HOLDFAST_URL") != "":
		*serverURL, s.dataDir = c.env("HOLDFAST_URL"), ""
	case s.dataDir == "":
		return c.misuse("say where the data is: --url URL for a running server, or --data DIR to open a directory directly.\nRun \"holdfast mcp --help\" for details.")
	}
	if *tools != "" && *tools != mcp.ToolsCore && *tools != mcp.ToolsAll && *tools != mcp.ToolsAdmin {
		return c.misuse("tool set %q is not valid; use core, all or admin", *tools)
	}
	if s.namespace != "" {
		if err := engine.ValidateNamespace(s.namespace); err != nil {
			return c.misuse("%v", err)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var serve func() error
	if *serverURL != "" {
		endpoint, err := mcpEndpoint(*serverURL, s.namespace, *tools)
		if err != nil {
			return c.misuse("%v", err)
		}
		relay := &mcp.Relay{URL: endpoint, APIKey: c.env("HOLDFAST_API_KEY"), Client: c.http}
		serve = func() error { return relay.Serve(ctx, c.stdin, c.stdout) }
	} else {
		logger, err := c.logger(c.envOr("HOLDFAST_LOG_LEVEL", "warn"), c.env("HOLDFAST_LOG_FORMAT"))
		if err != nil {
			return c.misuse("%v", err)
		}
		eng, err := c.open(s, logger)
		if err != nil {
			if engine.CodeOf(err) == engine.CodeFailedPrecondition {
				return c.fail("%v\nTo share one data directory between several clients, run \"holdfast serve\" and connect each with \"holdfast mcp --url\".", err)
			}
			return c.fail("%v", err)
		}
		defer eng.Close()
		if *tools == "" {
			*tools = c.envOr("HOLDFAST_MCP_TOOLS", mcp.ToolsCore)
		}
		svc := api.New(eng, api.Options{DefaultNamespace: s.namespace})
		mcpServer, err := mcp.New(mcp.Options{Service: svc, Version: buildVersion(), Tools: *tools, Logger: logger})
		if err != nil {
			return c.misuse("%v", err)
		}
		serve = func() error { return mcpServer.ServeStdio(ctx, c.stdin, c.stdout) }
	}

	// The loop ends when the client closes stdin. A signal ends it too, even
	// though the read on stdin cannot be interrupted: we stop waiting for it.
	done := make(chan error, 1)
	go func() { done <- serve() }()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			return c.fail("%v", err)
		}
	case <-ctx.Done():
	}
	return exitOK
}

// mcpEndpoint turns a server address into the URL of its MCP endpoint, with
// the connection's namespace and tool set as query parameters.
func mcpEndpoint(base, namespace, tools string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("server URL %q is not valid; it should look like %s", base, defaultURL)
	}
	if u.Path = strings.TrimRight(u.Path, "/"); !strings.HasSuffix(u.Path, "/mcp") {
		u.Path += "/mcp"
	}
	q := u.Query()
	if namespace != "" {
		q.Set("namespace", namespace)
	}
	if tools != "" {
		q.Set("tools", tools)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (c *cli) healthcheck(args []string) int {
	fs := flag.NewFlagSet("holdfast healthcheck", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	target := fs.String("url", c.healthURL(), "`URL` of the server to check ($HOLDFAST_URL)")
	if wantsHelp(args) {
		fmt.Fprint(c.stdout, "Check that a Holdfast server is up: exit 0 if it answers /healthz, 1 if not.\n\nUsage: holdfast healthcheck [--url URL]\n\nFlags:\n")
		fs.SetOutput(c.stdout)
		fs.PrintDefaults()
		return exitOK
	}
	if err := fs.Parse(args); err != nil {
		return c.misuse("%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cl := &client.Client{BaseURL: *target, HTTP: c.http}
	if err := cl.Healthy(ctx); err != nil {
		return c.fail("unhealthy: %v", err)
	}
	fmt.Fprintln(c.stdout, "ok")
	return exitOK
}

// healthURL is where healthcheck looks by default. Inside the container the
// server's own listen address is the best clue to its port.
func (c *cli) healthURL() string {
	if u := c.env("HOLDFAST_URL"); u != "" {
		return u
	}
	if _, port, err := net.SplitHostPort(c.env("HOLDFAST_ADDR")); err == nil && port != "" {
		return "http://127.0.0.1:" + port
	}
	return defaultURL
}
