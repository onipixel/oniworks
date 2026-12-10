package app

import (
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/onipixel/oniworks/framework/config"
	fwerrors "github.com/onipixel/oniworks/framework/errors"
	onihttp "github.com/onipixel/oniworks/framework/http"
	"github.com/onipixel/oniworks/framework/middleware"
	"github.com/onipixel/oniworks/framework/routing"
)

// Application is the central OniWorks application object.
// It wires together the IoC container, config, router, and HTTP kernel.
type Application struct {
	*Container
	Config *config.Config
	Router *routing.Router
	Logger *slog.Logger

	kernel    *onihttp.Kernel
	bootMu    sync.Mutex
	providers []ServiceProvider
	booted    bool
	loadErr   error // first config load error; surfaced by Serve/Err
}

// New creates and returns a new Application with sensible defaults.
func New() *Application {
	return &Application{
		Container: NewContainer(),
		Config:    config.New(),
		Router:    routing.New(),
		Logger:    slog.Default(),
	}
}

// Load reads one or more config files (YAML, TOML) and/or .env files.
// Files are loaded in order; later values override earlier ones.
//
// A load failure is recorded and fails the application fast: Serve/ServeAddr
// refuse to start and return the error (also available via Err). Running with
// silently-missing config is worse than not starting.
//
//	oni.Load("config/app.yaml", ".env")
func (a *Application) Load(files ...string) *Application {
	for _, f := range files {
		ext := filepath.Ext(f)
		switch {
		case ext == ".env", ext == "", strings.HasPrefix(filepath.Base(f), ".env"): // .env, .env.local, .env.production
			if err := config.LoadEnv(f); err != nil {
				a.failLoad(fmt.Errorf("app: load env file %q: %w", f, err))
			}
		default:
			if err := config.Load(a.Config, f); err != nil {
				a.failLoad(fmt.Errorf("app: load config file %q: %w", f, err))
			}
		}
	}
	return a
}

// LoadDir loads all YAML/TOML config files from a directory, keyed by filename.
// Like Load, a failure is recorded and returned by Serve/Err (fail fast).
//
//	oni.LoadDir("config/")  // loads config/app.yaml as "app.*", config/database.yaml as "database.*"
func (a *Application) LoadDir(dir string) *Application {
	if err := config.LoadDir(a.Config, dir); err != nil {
		a.failLoad(fmt.Errorf("app: load config directory %q: %w", dir, err))
	}
	return a
}

// failLoad records the first configuration error and logs it.
func (a *Application) failLoad(err error) {
	a.Logger.Error("configuration load failed", "error", err)
	if a.loadErr == nil {
		a.loadErr = err
	}
}

// Err returns the first configuration load error, if any. Serve returns it
// automatically; call Err directly when not using Serve (e.g. CLI commands).
func (a *Application) Err() error { return a.loadErr }

// Register adds one or more service providers. Register is called before Boot.
// If the application has already booted, late-registered providers are booted
// immediately so they are never left half-initialized.
func (a *Application) Register(providers ...ServiceProvider) *Application {
	a.bootMu.Lock()
	a.providers = append(a.providers, providers...)
	alreadyBooted := a.booted
	a.bootMu.Unlock()

	for _, p := range providers {
		p.Register(a)
	}
	if alreadyBooted {
		for _, p := range providers {
			p.Boot(a)
		}
	}
	return a
}

// Boot calls Boot() on all registered providers in registration order.
// Boot is called automatically by Serve; call it manually if you need services
// before starting the server (e.g. in CLI commands). Boot is safe for
// concurrent use and runs each provider's Boot exactly once.
func (a *Application) Boot() *Application {
	a.bootMu.Lock()
	if a.booted {
		a.bootMu.Unlock()
		return a
	}
	providers := a.providers
	a.booted = true
	a.bootMu.Unlock()

	for _, p := range providers {
		p.Boot(a)
	}
	return a
}

// Route registers routes on the application router using a callback.
//
//	oni.Route(func(r *routing.Router) {
//	    r.Get("/", HomeHandler)
//	    r.Group("/api/v1", func(r *routing.Group) { ... })
//	})
func (a *Application) Route(fn func(*routing.Router)) *Application {
	fn(a.Router)
	return a
}

// Use appends global middleware to the application router.
func (a *Application) Use(mw ...onihttp.MiddlewareFunc) *Application {
	a.Router.Use(mw...)
	return a
}

// Serve starts the HTTP server on server.host and server.port (APP_PORT, when
// set, overrides the port). It blocks until shutdown.
func (a *Application) Serve() error {
	if err := a.loadErr; err != nil {
		return err
	}
	port, err := a.serverPort()
	if err != nil {
		return err
	}
	a.Boot()
	a.wireDefaults()

	cfg := onihttp.ServerConfig{
		Host:        a.Config.String("server.host", ""),
		Port:        port,
		TLSCertFile: a.Config.String("server.tls_cert", ""),
		TLSKeyFile:  a.Config.String("server.tls_key", ""),
	}

	a.kernel = onihttp.NewKernel(cfg, a.Router).WithLogger(a.Logger)
	a.Logger.Info("OniWorks ready", "addr", fmt.Sprintf("%s:%d", cfg.Host, cfg.Port))
	return a.kernel.Serve()
}

// serverPort is the port Serve listens on: the APP_PORT environment variable
// when set (that is how `oni serve --port` reaches the app), else the
// server.port config key, else 8080.
func (a *Application) serverPort() (int, error) {
	env := os.Getenv("APP_PORT")
	if env == "" {
		return a.Config.Int("server.port", 8080), nil
	}
	port, err := strconv.Atoi(env)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("app: APP_PORT %q is not a port number", env)
	}
	return port, nil
}

// ServeAddr starts the server on the given address (overrides config).
// Useful for testing.
func (a *Application) ServeAddr(addr string) error {
	if err := a.loadErr; err != nil {
		return err
	}
	a.Boot()
	a.wireDefaults()
	cfg := onihttp.DefaultServerConfig()
	// Parse host:port from addr
	host, portStr, err := net.SplitHostPort(addr)
	if err == nil {
		port := 8080
		if p, err := strconv.Atoi(portStr); err == nil {
			port = p
		}
		cfg.Host = host
		cfg.Port = port
	}
	a.kernel = onihttp.NewKernel(cfg, a.Router).WithLogger(a.Logger)
	return a.kernel.Serve()
}

// wireDefaults installs the framework's default error handler and panic
// recovery before the server starts.
//
// The error handler is chosen by environment (APP_ENV / app.env) via
// errors.HandlerForEnv: only explicit dev environments ("local", "dev",
// "development", "debug") render stack traces. APP_DEBUG=true alone no longer
// enables debug error pages, so a stray debug flag in production can never
// leak internals.
func (a *Application) wireDefaults() {
	a.Router.OnError(fwerrors.HandlerForEnv(a.EnvName()))
	// Recovery is prepended so a panicking handler returns a clean 500 instead
	// of resetting the connection. Duplicate Recovery (if the app also added
	// one) is harmless: the innermost one recovers first.
	a.Router.Use(middleware.Recovery(middleware.RecoveryConfig{Logger: a.Logger}))
}

// SetLogger replaces the application logger.
func (a *Application) SetLogger(l *slog.Logger) *Application {
	a.Logger = l
	slog.SetDefault(l)
	return a
}

// Env is a shortcut to read an environment variable with a fallback.
func (a *Application) Env(key, def string) string {
	return config.Env(key, def)
}

// IsDebug reports whether the application is running in debug mode.
func (a *Application) IsDebug() bool {
	return a.Config.Bool("app.debug", false) || os.Getenv("APP_DEBUG") == "true"
}

// EnvName returns the application environment name (app.env config key,
// falling back to the APP_ENV environment variable).
func (a *Application) EnvName() string {
	return a.Config.String("app.env", os.Getenv("APP_ENV"))
}

// IsProduction reports whether APP_ENV is "production".
func (a *Application) IsProduction() bool {
	return a.EnvName() == "production"
}
