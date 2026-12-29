// Command ihproxy runs the Java Edition and Bedrock Edition proxies.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	flag "github.com/spf13/pflag"

	"github.com/Dainsleif233/ihproxy/internal/bedrock"
	"github.com/Dainsleif233/ihproxy/internal/config"
	"github.com/Dainsleif233/ihproxy/internal/java"
)

var version = "dev"

const usage = `ihproxy - Minecraft Java Edition and Bedrock Edition proxy

Usage:
  ihproxy run     -c FILE [-d]            run every proxy section present in FILE
  ihproxy java    [-c FILE] [flags]       run only the Java Edition proxy
  ihproxy bedrock [-c FILE] [flags]       run only the Bedrock Edition proxy
  ihproxy check   -c FILE                 validate FILE and exit
  ihproxy version                         print the version

Global flags:
  -h, --help       show help
  -V, --version    print the version

Run "ihproxy <command> --help" for the flags of a command.
`

// exitError carries a process exit code.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string { return e.err.Error() }

func main() {
	log.SetFlags(log.LstdFlags)
	err := run(os.Args[1:], os.Stdout, os.Stderr)
	if err == nil {
		return
	}
	code := 1
	var ee *exitError
	if errors.As(err, &ee) {
		code = ee.code
	}
	if !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "ihproxy:", err)
	} else {
		code = 0
	}
	os.Exit(code)
}

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return &exitError{2, errors.New("missing command")}
	}
	cmd, args := args[0], args[1:]
	switch cmd {
	case "run":
		return cmdRun(args, stderr)
	case "java":
		return cmdJava(args, stdout, stderr)
	case "bedrock":
		return cmdBedrock(args, stdout, stderr)
	case "check":
		return cmdCheck(args, stdout, stderr)
	case "version", "-V", "--version":
		fmt.Fprintln(stdout, "ihproxy", version)
		return nil
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return nil
	default:
		fmt.Fprint(stderr, usage)
		return &exitError{2, fmt.Errorf("unknown command %q", cmd)}
	}
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("ihproxy "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.SortFlags = false
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: ihproxy %s [flags]\n\nFlags:\n%s", name, fs.FlagUsages())
	}
	return fs
}

// commonFlags registers the flags every command shares.
type commonFlags struct {
	config string
	debug  bool
	check  bool
}

func addCommon(fs *flag.FlagSet, c *commonFlags, configHelp string, withCheck bool) {
	fs.StringVarP(&c.config, "config", "c", "", configHelp)
	fs.BoolVarP(&c.debug, "debug", "d", false, "verbose logging")
	if withCheck {
		fs.BoolVarP(&c.check, "check", "t", false, "validate the configuration and exit")
	}
}

func parseFlags(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return &exitError{2, err}
	}
	if fs.NArg() > 0 {
		return &exitError{2, fmt.Errorf("unexpected argument %q", fs.Arg(0))}
	}
	return nil
}

func loadFile(path string) (*config.File, error) {
	if path == "" {
		return config.Default(), nil
	}
	return config.Load(path)
}

func invalid(err error) error {
	return &exitError{2, fmt.Errorf("invalid config: %w", err)}
}

// proxy is a runnable, validated proxy.
type proxy struct {
	name  string
	serve func(context.Context) error
}

func buildJava(cfg *java.Config) (*proxy, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, invalid(fmt.Errorf("java: %w", err))
	}
	srv, err := java.NewServer(cfg)
	if err != nil {
		return nil, invalid(fmt.Errorf("java: %w", err))
	}
	return &proxy{"java", srv.Serve}, nil
}

func buildBedrock(cfg *bedrock.Config) (*proxy, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, invalid(err)
	}
	srv, err := bedrock.NewServer(cfg)
	if err != nil {
		return nil, invalid(fmt.Errorf("bedrock: %w", err))
	}
	return &proxy{"bedrock", srv.Serve}, nil
}

// buildAll validates every present section.
func buildAll(f *config.File) ([]*proxy, error) {
	var proxies []*proxy
	if f.Java != nil {
		p, err := buildJava(f.Java)
		if err != nil {
			return nil, err
		}
		proxies = append(proxies, p)
	}
	if f.Bedrock != nil {
		p, err := buildBedrock(f.Bedrock)
		if err != nil {
			return nil, err
		}
		proxies = append(proxies, p)
	}
	if len(proxies) == 0 {
		return nil, invalid(errors.New("no [java] or [bedrock] section"))
	}
	return proxies, nil
}

// serveAll runs proxies until a signal arrives or one of them fails.
func serveAll(proxies []*proxy) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	for _, p := range proxies {
		wg.Add(1)
		go func(p *proxy) {
			defer wg.Done()
			if err := p.serve(ctx); err != nil {
				mu.Lock()
				if first == nil {
					first = fmt.Errorf("%s: %w", p.name, err)
				}
				mu.Unlock()
			}
			cancel()
		}(p)
	}
	wg.Wait()
	return first
}

func cmdRun(args []string, stderr io.Writer) error {
	fs := newFlagSet("run", stderr)
	var c commonFlags
	addCommon(fs, &c, "path to the TOML config (required)", false)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if c.config == "" {
		return &exitError{2, errors.New("run: --config is required")}
	}
	f, err := config.Load(c.config)
	if err != nil {
		return err
	}
	if c.debug {
		f.SetDebug()
	}
	proxies, err := buildAll(f)
	if err != nil {
		return err
	}
	return serveAll(proxies)
}

func cmdCheck(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("check", stderr)
	var path string
	fs.StringVarP(&path, "config", "c", "", "path to the TOML config (required)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if path == "" {
		return &exitError{2, errors.New("check: --config is required")}
	}
	f, err := config.Load(path)
	if err != nil {
		return err
	}
	proxies, err := buildAll(f)
	if err != nil {
		return err
	}
	names := make([]string, len(proxies))
	for i, p := range proxies {
		names[i] = p.name
	}
	fmt.Fprintf(stdout, "configuration OK (%s)\n", strings.Join(names, ", "))
	return nil
}

func cmdJava(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("java", stderr)
	var c commonFlags
	addCommon(fs, &c, "TOML config whose [java] section is used", true)
	listen := fs.StringP("listen", "l", "", "TCP listen address, e.g. :25565")
	backend := fs.StringP("backend", "b", "", "backend host:port")
	host := fs.StringP("handshake-host", "H", "", "hostname written into the backend handshake")
	motd := fs.StringP("motd", "m", "", "MOTD shown in the server list")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	f, err := loadFile(c.config)
	if err != nil {
		return err
	}
	if f.Java == nil {
		f.Java = java.DefaultConfig()
	}
	if c.debug {
		f.SetDebug()
	} else {
		f.Java.Debug, f.Java.LogConnections = f.Debug, f.LogConnections
	}
	cfg := f.Java
	set(&cfg.Listen, *listen)
	set(&cfg.Backend, *backend)
	set(&cfg.HandshakeHost, *host)
	set(&cfg.MOTD, *motd)
	p, err := buildJava(cfg)
	if err != nil {
		return err
	}
	if c.check {
		fmt.Fprintln(stdout, "configuration OK (java)")
		return nil
	}
	return serveAll([]*proxy{p})
}

func cmdBedrock(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("bedrock", stderr)
	var c commonFlags
	addCommon(fs, &c, "TOML config whose [bedrock] section is used", true)
	listen := fs.StringP("listen", "l", "", "TCP signaling listen address, e.g. :19132")
	mediaListen := fs.StringP("media-listen", "L", "", "UDP media listen address (default: same as --listen)")
	advertise := fs.StringSliceP("advertise", "a", nil, "proxy IP written into answers; repeat or comma-separate")
	backend := fs.StringP("backend", "b", "", "backend signaling host:port")
	backendTLS := fs.BoolP("backend-tls", "T", false, "use HTTPS for backend signaling")
	host := fs.StringP("host", "H", "", "Host header and SNI sent to the backend")
	motd := fs.StringP("motd", "m", "", "replace the server name in the server card")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	f, err := loadFile(c.config)
	if err != nil {
		return err
	}
	if f.Bedrock == nil {
		f.Bedrock = bedrock.DefaultConfig()
	}
	if c.debug {
		f.SetDebug()
	} else {
		f.Bedrock.Debug, f.Bedrock.LogConnections = f.Debug, f.LogConnections
	}
	cfg := f.Bedrock
	set(&cfg.Listen, *listen)
	set(&cfg.MediaListen, *mediaListen)
	set(&cfg.Backend, *backend)
	set(&cfg.Host, *host)
	set(&cfg.MOTD, *motd)
	if *backendTLS {
		cfg.BackendTLS = true
	}
	if len(*advertise) > 0 {
		cfg.Advertise = nil
		for _, ip := range *advertise {
			ip = strings.TrimSpace(ip)
			if net.ParseIP(ip) == nil {
				return &exitError{2, fmt.Errorf("--advertise: %q is not an IP address", ip)}
			}
			cfg.Advertise = append(cfg.Advertise, ip)
		}
	}
	p, err := buildBedrock(cfg)
	if err != nil {
		return err
	}
	if c.check {
		fmt.Fprintln(stdout, "configuration OK (bedrock)")
		return nil
	}
	return serveAll([]*proxy{p})
}

func set(dst *string, value string) {
	if value != "" {
		*dst = value
	}
}
