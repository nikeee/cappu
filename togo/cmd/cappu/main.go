// Command cappu is the Go build's entry point. The CLI surface is declared as a
// kong struct (one field per subcommand); kong parses os.Args into it and
// generates --help / --version, replacing the hand-rolled parser and USAGE
// string the Node build (src/cli/main.ts) maintains by hand.
//
// Commands return an exit code via cli.RunX; a command's Run wraps that in
// cmdErr so the process exit code is preserved (0/1/2), which kong's plain
// error path would otherwise flatten.
package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/alecthomas/kong"

	"github.com/nikeee/cappu/internal/bspserver"
	"github.com/nikeee/cappu/internal/cli"
	"github.com/nikeee/cappu/internal/config"
	"github.com/nikeee/cappu/internal/dapserver"
	"github.com/nikeee/cappu/internal/lspserver"
	"github.com/nikeee/cappu/internal/mcp"
	"github.com/nikeee/cappu/internal/meta"
)

// CLI is the full command surface. Global flags sit at the top level (inherited
// by every command); each command is a struct field tagged cmd:"".
type CLI struct {
	Config  string           `short:"c" placeholder:"<file>" help:"Project config (default: ./cappu.json, JSONC)."`
	Version kong.VersionFlag `help:"Show the version"`

	Init         initCmd         `cmd:"" help:"Scaffold a project and write cappu.json"`
	ConfigSchema configSchemaCmd `cmd:"" name:"config-schema" help:"Print the JSON Schema for cappu.json"`
	Install      installCmd      `cmd:"" help:"Download the cappu.json dependencies"`
	Update       updateCmd       `cmd:"" help:"Bump declared dependencies to newest stable"`
	VersionCmd   versionCmd      `cmd:"" name:"version" help:"Bump the project version in cappu.json"`
	Verify       verifyCmd       `cmd:"" help:"Check installed jars against cappu-lock.json"`
	Audit        auditCmd        `cmd:"" help:"Scan resolved dependencies for vulnerabilities"`
	Licenses     licensesCmd     `cmd:"" help:"Print every dependency and its license"`
	Add          addCmd          `cmd:"" help:"Add dependencies and install them"`
	Remove       removeCmd       `cmd:"" help:"Remove dependencies and re-resolve"`
	Outdated     outdatedCmd     `cmd:"" help:"List dependencies with a newer published version"`
	Tree         treeCmd         `cmd:"" help:"Print the resolved dependency graph as a tree, per configuration"`
	Publish      publishCmd      `cmd:"" help:"Build the jar, generate its POM, and upload"`
	Search       searchCmd       `cmd:"" help:"Search the configured package sources"`
	Show         showCmd         `cmd:"" help:"Show a detail card for one package (group:artifact[:version])"`
	Run          runCmd          `cmd:"" help:"Compile the project and run it on the JVM"`
	Test         testCmd         `cmd:"" help:"Compile src/test/java and run JUnit"`
	SelfUpgrade  selfUpgradeCmd  `cmd:"" name:"self-upgrade" help:"Replace this binary with the latest CD build"`
	Rage         rageCmd         `cmd:"" help:"Print version/environment info and the issue tracker URL; --open also opens it in your browser"`
	Cache        cacheCmd        `cmd:"" help:"Manage the global download cache"`
	Clean        cleanCmd        `cmd:"" help:"Remove the project's build output (dist/ and the build trees under .cappu/)"`
	Completion   completionCmd   `cmd:"" help:"Print a shell completion script (bash or zsh)"`
	Lsp          lspCmd          `cmd:"" help:"Start the Java language server (JSON-RPC)"`
	Mcp          mcpCmd          `cmd:"" help:"Start the MCP server for agents (over stdio)"`
	Dap          dapCmd          `cmd:"" help:"Start the debug adapter (Debug Adapter Protocol over stdio)"`
	Bsp          bspCmd          `cmd:"" help:"Start the build server (Build Server Protocol over stdio); --install writes .bsp/cappu.json"`
	Compile      compileCmd      `cmd:"" help:"Compile .java files to .class bytecode"`
	Check        checkCmd        `cmd:"" help:"Type-check with cappu's own checker (the LSP's diagnostics) without writing class files"`
	Format       formatCmd       `cmd:"" help:"Format .java files (google-java-format compatible)"`
	Decompile    decompileCmd    `cmd:"" help:"Reconstruct Java source from compiled .class files and jars (no JDK needed); --disasm prints the bytecode in javap -c -p layout instead"`
}

// --- exit-code plumbing ------------------------------------------------------

// cmdErr carries a process exit code out of a command's Run method.
type cmdErr int

func (c cmdErr) Error() string { return fmt.Sprintf("exit status %d", int(c)) }

// exit turns a CLI exit code into the error kong's Run dispatch expects.
func exit(code int) error {
	if code == 0 {
		return nil
	}
	return cmdErr(code)
}

// appState lazily loads the project config so the pre-config commands (init,
// cache, self-upgrade, rage) never touch a possibly-broken cappu.json.
type appState struct {
	configPath string
	cfg        *config.Config
	loaded     bool
}

func (a *appState) config() (*config.Config, error) {
	if !a.loaded {
		wd, err := os.Getwd()
		if err != nil {
			wd = "."
		}
		cfg, err := config.Load(a.configPath, wd)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cappu: %s\n", err)
			cli.EmitErrorAnnotation(err.Error())
			return nil, cmdErr(2)
		}
		a.cfg, a.loaded = cfg, true
	}
	return a.cfg, nil
}

// --- commands ----------------------------------------------------------------

type initCmd struct {
	Yes        bool `short:"y" help:"Take defaults"`
	WithSchema bool `name:"with-schema" help:"Also write cappu.schema.json"`
}

func (c *initCmd) Run(a *appState) error { return exit(cli.RunInit(a.configPath, c.WithSchema, c.Yes)) }

type installCmd struct {
	Verbose bool `short:"v" help:"List every installed jar"`
	Locked  bool `help:"Fail (without downloading) if cappu-lock.json is stale or missing"`
}

func (c *installCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	return exit(cli.RunInstall(cfg, c.Verbose, c.Locked))
}

type updateCmd struct{}

func (c *updateCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	return exit(cli.RunUpdate(a.configPath, cfg))
}

type versionCmd struct {
	// No kong enum/required: RunVersion validates and exits 2 with the same
	// message as the TS build (kong would exit 1 with its own text).
	Release string `arg:"" optional:"" help:"major|minor|patch"`
}

func (c *versionCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	return exit(cli.RunVersion(c.Release, a.configPath, cfg))
}

type verifyCmd struct{}

func (c *verifyCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	return exit(cli.RunVerify(cfg))
}

type auditCmd struct {
	NoCache bool `name:"no-cache" help:"Ignore all caches (fresh scan)"`
	// Go build only: an auditOptions.ignore entry matching no finding is then a
	// warning instead of an error.
	AllowStaleIgnores bool `name:"allow-stale-ignores" help:"Warn instead of fail when an auditOptions.ignore entry matches no finding"`
	// Pointer: an explicit empty --format must be an error (like the TS
	// build), not fall back to the default.
	Format *string `name:"format" help:"Output format: text|sarif (default: text; sarif under an AI agent)"`
	JSON   bool    `name:"json" hidden:""`
}

func (c *auditCmd) Run(a *appState) error {
	if c.JSON {
		// Same rejection as the TS build (src/cli/main.ts): audit has --format.
		fmt.Fprint(os.Stderr, "cappu: `audit` uses --format (text|sarif), not --json\n")
		return exit(2)
	}
	cfg, err := a.config()
	if err != nil {
		return err
	}
	return exit(cli.RunAudit(cfg, c.NoCache, c.AllowStaleIgnores, c.Format))
}

type licensesCmd struct {
	JSON bool `name:"json" help:"Emit machine-readable"`
}

func (c *licensesCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	return exit(cli.RunLicenses(cfg, c.JSON || cli.AgentEnabled(os.Getenv)))
}

type addCmd struct {
	// No kong enum/required: RunAdd resolves aliases (a, i, ap, ti, p) and exits
	// 2 with the same usage text as the TS build (kong would reject aliases).
	Configuration string   `arg:"" optional:"" help:"api|implementation|compileOnly|runtimeOnly|annotationProcessor|testImplementation|testRuntimeOnly|testAnnotationProcessor|platform"`
	Coordinates   []string `arg:"" optional:"" name:"coord" help:"group:artifact[:version] ... (no version: the platform's, else the newest conflict-free)"`
	Classifier    string   `help:"Artifact classifier of the added entries, e.g. linux-x86_64"`
	Exclude       []string `help:"Transitive group:artifact to exclude below the added entries (repeatable; either side may be *)"`
}

func (c *addCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	return exit(cli.RunAdd(c.Configuration, c.Coordinates, cli.AddOptions{Classifier: c.Classifier, Exclude: c.Exclude}, a.configPath, cfg))
}

type removeCmd struct {
	// No kong enum/required: RunRemove resolves aliases (a, i, ap, ti, p) and
	// exits 2 with the same usage text as the TS build.
	Configuration string   `arg:"" optional:"" help:"api|implementation|compileOnly|runtimeOnly|annotationProcessor|testImplementation|testRuntimeOnly|testAnnotationProcessor|platform"`
	Coordinates   []string `arg:"" optional:"" name:"coord" help:"group:artifact ..."`
}

func (c *removeCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	return exit(cli.RunRemove(c.Configuration, c.Coordinates, a.configPath, cfg))
}

type outdatedCmd struct{}

func (c *outdatedCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	return exit(cli.RunOutdated(cfg))
}

type treeCmd struct {
	JSON bool `name:"json" help:"Emit the forest machine-readable"`
}

func (c *treeCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	return exit(cli.RunTree(cfg, c.JSON || cli.AgentEnabled(os.Getenv)))
}

type publishCmd struct {
	Repo string `placeholder:"<url>" help:"Target Maven registry"`
}

func (c *publishCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	return exit(cli.RunPublish(cfg, c.Repo))
}

type searchCmd struct {
	Query []string `arg:"" optional:"" help:"Search terms"`
	JSON  bool     `name:"json" help:"Emit matches machine-readable"`
}

func (c *searchCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	query := strings.TrimSpace(strings.Join(c.Query, " "))
	if query == "" {
		fmt.Fprintln(os.Stderr, "cappu: search needs a query, e.g. `cappu search gson`")
		return cmdErr(2)
	}
	return exit(cli.RunSearch(query, cfg, c.JSON || cli.AgentEnabled(os.Getenv)))
}

type showCmd struct {
	Coord string `arg:"" optional:"" help:"group:artifact[:version] (latest if the version is omitted)"`
	JSON  bool   `name:"json" help:"Emit the card machine-readable"`
}

func (c *showCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	if c.Coord == "" {
		fmt.Fprintln(os.Stderr, "cappu: show needs a package, e.g. `cappu show com.google.code.gson:gson`")
		return cmdErr(2)
	}
	return exit(cli.RunShow(c.Coord, cfg, c.JSON || cli.AgentEnabled(os.Getenv)))
}

type testCmd struct {
	Class      []string `sep:"none" placeholder:"<name>" help:"Run only this test class: fully qualified, a simple name or a * pattern (repeatable)"`
	Method     []string `sep:"none" placeholder:"<class>#<method>" help:"Run only this test method, the class as for --class; #method(int,java.lang.String) picks one overload (repeatable)"`
	IncludeTag []string `sep:"none" name:"include-tag" placeholder:"<tag>" help:"Run only tests matching this JUnit tag or tag expression (repeatable)"`
	ExcludeTag []string `sep:"none" name:"exclude-tag" placeholder:"<tag>" help:"Skip tests matching this JUnit tag or tag expression (repeatable)"`
	FailFast   bool     `name:"fail-fast" help:"Stop the run at the first failing test (no summary, no complete JUnit XML report)"`
	JvmArg     []string `sep:"none" name:"jvm-arg" placeholder:"<arg>" help:"Extra JVM argument for this run, after testOptions.jvmArgs; write --jvm-arg=-Xmx1g (repeatable)"`
}

func (c *testCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	return exit(cli.RunTest(cfg, cli.TestFlags{
		Classes: c.Class, Methods: c.Method, IncludeTags: c.IncludeTag, ExcludeTags: c.ExcludeTag, FailFast: c.FailFast,
		JvmArgs: c.JvmArg,
	}))
}

type runCmd struct {
	JvmArg []string `sep:"none" name:"jvm-arg" placeholder:"<arg>" help:"Extra JVM argument for this run, after runOptions.jvmArgs; write --jvm-arg=-Xmx1g, before the program arguments (repeatable)"`
	Args   []string `arg:"" optional:"" passthrough:"" help:"Arguments passed to the program (after --)"`
}

func (c *runCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	// kong's passthrough keeps the literal "--" separator; the TS parser
	// (parseArgs) strips it, so drop it for arg parity with `run -- x`.
	args := c.Args
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	return exit(cli.RunRun(args, c.JvmArg, cfg))
}

type selfUpgradeCmd struct{}

func (*selfUpgradeCmd) Run(*appState) error { return exit(cli.RunSelfUpgrade()) }

type rageCmd struct {
	Open bool `help:"Also open the issue tracker in your default browser"`
}

func (c *rageCmd) Run(*appState) error { return exit(cli.RunRage(c.Open)) }

type configSchemaCmd struct{}

func (*configSchemaCmd) Run(*appState) error { return exit(cli.RunConfigSchema()) }

type completionCmd struct {
	// No kong enum/required: RunCompletion exits 2 with the same message as
	// the TS build (kong would exit 1 with its own text).
	Shell string `arg:"" optional:"" help:"bash|zsh"`
}

func (c *completionCmd) Run(*appState) error { return exit(cli.RunCompletion(c.Shell)) }

type cacheCmd struct {
	Clean  cacheCleanCmd  `cmd:"" help:"Remove the global download cache"`
	Verify cacheVerifyCmd `cmd:"" help:"Check cached artifacts against the hashes recorded beside them"`
}

type cacheCleanCmd struct{}

func (*cacheCleanCmd) Run(*appState) error { return exit(cli.RunCache([]string{"clean"})) }

type cacheVerifyCmd struct{}

func (*cacheVerifyCmd) Run(*appState) error { return exit(cli.RunCache([]string{"verify"})) }

type cleanCmd struct{}

func (*cleanCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	return exit(cli.RunClean(cfg))
}

type lspCmd struct {
	Port string `short:"p" placeholder:"<port>" help:"Listen on a TCP port of 127.0.0.1 instead of stdio"`
}

func (c *lspCmd) Run(a *appState) error {
	// Absent cappu.json is fine (JDK stub + open documents only); a malformed
	// one is fatal before serving, like the TS CLI (src/cli/main.ts).
	cfg, err := a.config()
	if err != nil {
		return err
	}
	if c.Port != "" {
		conn, cerr := acceptOne("lsp", c.Port)
		if cerr != nil {
			return cerr
		}
		defer func() { _ = conn.Close() }()
		return lspExit(lspserver.NewServer(cfg).Run(conn, conn))
	}
	return lspExit(lspserver.Serve(cfg))
}

// acceptOne validates the port like the TS build (exit 2 on a non-numeric or
// out-of-range value), listens on 127.0.0.1 only, announces the bound port on
// stderr (so -p 0 is usable), and returns the first accepted connection (one
// session per process). Mirrors src/cli/lsp.ts / dap.ts. Loopback only: the
// first connection gets a session without authentication, which reads the
// project at any rootUri it names (lsp) or launches programs and evaluates
// expressions in them (dap).
func acceptOne(name, portArg string) (net.Conn, error) {
	port, perr := strconv.Atoi(portArg)
	if perr != nil || port < 0 || port > 65535 {
		fmt.Fprintf(os.Stderr, "cappu: invalid port '%s'\n", portArg)
		return nil, cmdErr(2)
	}
	ln, lerr := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if lerr != nil {
		fmt.Fprintln(os.Stderr, "cappu:", lerr)
		return nil, cmdErr(1)
	}
	fmt.Fprintf(os.Stderr, "cappu %s listening on port %d\n", name, ln.Addr().(*net.TCPAddr).Port)
	conn, aerr := ln.Accept()
	_ = ln.Close()
	if aerr != nil {
		fmt.Fprintln(os.Stderr, "cappu:", aerr)
		return nil, cmdErr(1)
	}
	return conn, nil
}

// lspExit maps the server result to the LSP exit-code contract:
// exit-after-shutdown / EOF is 0, exit-without-shutdown is a silent 1
// (vscode-languageserver behavior), anything else prints and exits 1.
func lspExit(err error) error {
	if err == nil {
		return exit(0)
	}
	if errors.Is(err, lspserver.ErrExitWithoutShutdown) {
		return cmdErr(1)
	}
	fmt.Fprintln(os.Stderr, "cappu:", err)
	return cmdErr(1)
}

// The MCP server (cli/mcp.ts, services/mcpServer.ts) exposes the Java semantic
// engine to agents over stdio. An absent project config is fine (the project
// tools need one; the semantic tools work with the JDK stub alone), but a
// malformed one is fatal before serving, like the TS CLI.
type mcpCmd struct{}

func (*mcpCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	if serr := mcp.Serve(cfg); serr != nil {
		fmt.Fprintln(os.Stderr, "cappu:", serr)
		return exit(1)
	}
	return exit(0)
}

// The debug adapter (cli/dap.ts, services/dap/) compiles the project with debug
// info, launches its mainClass under JDWP, and bridges the Debug Adapter
// Protocol to JDWP over stdio (or --port TCP, on 127.0.0.1). Mirrors lspCmd.
type dapCmd struct {
	Port string `short:"p" placeholder:"<port>" help:"Listen on a TCP port of 127.0.0.1 instead of stdio"`
}

func (c *dapCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	var in io.Reader = os.Stdin
	var out io.Writer = os.Stdout
	if c.Port != "" {
		conn, cerr := acceptOne("dap", c.Port)
		if cerr != nil {
			return cerr
		}
		defer func() { _ = conn.Close() }()
		in, out = conn, conn
	}
	in, caught := endOnSignal(in)
	if serr := dapserver.Run(cfg, in, out); serr != nil {
		fmt.Fprintln(os.Stderr, "cappu:", serr)
		return exit(1)
	}
	if sig, ok := caught().(syscall.Signal); ok {
		return exit(128 + int(sig)) // as a shell reports a process the signal ended
	}
	return exit(0)
}

// endOnSignal is r until SIGTERM, SIGINT or SIGHUP (the terminal closed)
// arrives, then at its end: a client that ends `cappu dap` with a signal (VS
// Code sends SIGTERM after the disconnect is answered, it never closes stdin)
// ends the session as a closed input does, so the program it launched ends
// and its build tree goes. caught is the signal, nil before one. A second
// signal is not caught.
func endOnSignal(r io.Reader) (in io.Reader, caught func() os.Signal) {
	pr, pw := io.Pipe()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, os.Interrupt, syscall.SIGHUP)
	var got atomic.Value
	go func() {
		_, err := io.Copy(pw, r)
		_ = pw.CloseWithError(err)
	}()
	go func() {
		got.Store(<-signals)
		signal.Stop(signals)
		_ = pw.Close()
	}()
	return pr, func() os.Signal {
		sig, _ := got.Load().(os.Signal)
		return sig
	}
}

// The build server (nikeee/cappu#48) exposes the project as BSP build targets
// over stdio. --install writes the .bsp/cappu.json connection file BSP clients
// discover it by, instead of serving.
type bspCmd struct {
	Install bool `help:"Write .bsp/cappu.json (the BSP connection file) and exit"`
}

func (c *bspCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	if c.Install {
		path, ierr := bspserver.WriteConnectionFile(cfg)
		if ierr != nil {
			fmt.Fprintln(os.Stderr, "cappu:", ierr)
			return exit(1)
		}
		fmt.Println(path)
		return exit(0)
	}
	if serr := bspserver.Serve(cfg); serr != nil {
		if !errors.Is(serr, bspserver.ErrExitWithoutShutdown) {
			fmt.Fprintln(os.Stderr, "cappu:", serr)
		}
		return exit(1)
	}
	return exit(0)
}

type compileCmd struct {
	// Pointer: an explicit empty -o must be an error (like the TS build).
	Output   *string  `short:"o" placeholder:"<kind>" help:"classes | jar | fat-jar"`
	Artifact string   `placeholder:"<name>" help:"Jar base name in ./dist"`
	Quiet    bool     `short:"q" help:"Do not print each emitted .class file"`
	Files    []string `arg:"" optional:"" help:"Specific .java files to compile"`
}

func (c *compileCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	return exit(cli.RunCompile(c.Files, c.Output, c.Artifact, c.Quiet, cfg))
}

type checkCmd struct {
	Files []string `arg:"" optional:"" help:"Specific .java files to check"`
}

func (c *checkCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	return exit(cli.RunCheck(c.Files, cfg))
}

type decompileCmd struct {
	Files   []string `arg:"" optional:"" help:"The .class files and jars to decompile; names after a jar select classes of it (com.acme.Foo, com.acme.*)"`
	Disasm  bool     `help:"Print the bytecode in javap -c -p layout instead of Java source"`
	Out     string   `placeholder:"<dir>" help:"Write a file per class into this directory (com/acme/Foo.java) instead of printing"`
	Release int      `placeholder:"<n>" help:"Java release whose classes to take from a multi-release jar (default: compilerOptions.release, else the newest)"`
}

// Reads class files directly: no project config needed. Only a jar without
// --release asks the config, for the release a multi-release jar is read as.
func (c *decompileCmd) Run(a *appState) error {
	options := cli.DecompileOptions{Disasm: c.Disasm, Out: c.Out, Release: c.Release}
	if options.Release == 0 && slices.ContainsFunc(c.Files, cli.IsJarPath) {
		cfg, err := a.config()
		if err != nil {
			return err
		}
		if release := cfg.CompilerOptions.Release; release != nil {
			options.Release = *release
		}
	}
	return exit(cli.RunDecompile(c.Files, options))
}

type formatCmd struct {
	Write bool     `short:"w" help:"Rewrite the files in place (default: only check)"`
	Files []string `arg:"" optional:"" help:"Specific .java files to format"`
}

func (c *formatCmd) Run(a *appState) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	return exit(cli.RunFormat(c.Files, c.Write, cfg))
}

func main() {
	var root CLI
	parser, err := kong.New(&root,
		kong.Name("cappu"),
		kong.Description("The Java language server, package manager and build toolchain of your dreams."),
		kong.Vars{"version": meta.Version},
	)
	if err != nil {
		panic(err)
	}
	args := os.Args[1:]
	if len(args) == 0 {
		// Match the TS build (src/cli/main.ts): no args prints usage to
		// stdout and exits 2.
		parser.Exit = func(int) {}
		_, _ = parser.Parse([]string{"--help"})
		os.Exit(2)
	}
	ctx, err := parser.Parse(args)
	if err != nil {
		// Match the TS build's parse-error contract (exit 2, one-liner on
		// stderr) instead of kong's usage dump on stdout + exit 80.
		fmt.Fprintf(os.Stderr, "cappu: %s\nRun `cappu --help` for usage.\n", err)
		os.Exit(2)
	}
	app := &appState{configPath: root.Config}
	start := time.Now()
	err = ctx.Run(app)
	// Print how long the dependency/build commands took, however they exit.
	cli.PrintDurationFooter(ctx.Command(), time.Since(start))
	var ce cmdErr
	if errors.As(err, &ce) {
		os.Exit(int(ce))
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "cappu: %s\n", err)
		os.Exit(1)
	}
}
