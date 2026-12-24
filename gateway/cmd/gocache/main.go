// Command gocache is the unified pull-through caching gateway.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/arkan/regproxy/gateway/internal/aptcache"
	"github.com/arkan/regproxy/gateway/internal/cacheapi"
	"github.com/arkan/regproxy/gateway/internal/config"
	"github.com/arkan/regproxy/gateway/internal/gamecdn"
	"github.com/arkan/regproxy/gateway/internal/gateway"
	"github.com/arkan/regproxy/gateway/internal/pacman"
	nativepypi "github.com/arkan/regproxy/gateway/internal/pypi"
	"github.com/arkan/regproxy/internal/api"
	"github.com/arkan/regproxy/internal/auth"
	ociconfig "github.com/arkan/regproxy/internal/config"
	"github.com/arkan/regproxy/internal/fetch"
	"github.com/arkan/regproxy/internal/gc"
	"github.com/arkan/regproxy/internal/metrics"
	"github.com/arkan/regproxy/internal/store"
	"github.com/arkan/regproxy/internal/upstream"
)

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "gocache.yaml", "unified gateway configuration")
	flag.Parse()

	cfg, err := config.LoadFile(*configPath)
	if err != nil {
		return err
	}
	ociCfg, err := ociconfig.LoadFileOrEnv(cfg.OCI.ConfigFile)
	if err != nil {
		return err
	}
	st, err := store.Open(ociCfg.Store.Root)
	if err != nil {
		return err
	}
	defer st.Flush()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	metricsCollector := metrics.New(st)
	up, err := upstream.New(ociCfg, slog.Default(), metricsCollector)
	if err != nil {
		return err
	}

	authn := auth.Disabled()
	if ociCfg.Auth.HtpasswdFile != "" {
		loaded, loadErr := auth.New(ociCfg.Auth.HtpasswdFile)
		switch {
		case loadErr == nil:
			authn = loaded
		case errors.Is(loadErr, os.ErrNotExist):
			slog.Warn("htpasswd file not found; OCI write access is disabled", "path", ociCfg.Auth.HtpasswdFile)
		default:
			slog.Error("could not read htpasswd; OCI write access is disabled", "path", ociCfg.Auth.HtpasswdFile, "err", loadErr)
		}
	}
	if authn.Enabled() {
		slog.Info("OCI write access enabled", "htpasswd", ociCfg.Auth.HtpasswdFile)
	} else {
		slog.Warn("OCI write access is disabled: no usable accounts are configured")
	}

	registry := api.NewWithFetcher(
		st,
		fetch.New(st, up, ociCfg, slog.Default(), metricsCollector),
		ociCfg,
		slog.Default(),
		api.Options{Auth: authn, Metrics: metricsCollector},
	)
	pacmanHandler, err := pacman.New(cfg.Pacman)
	if err != nil {
		return fmt.Errorf("configure native Pacman cache: %w", err)
	}
	go pacmanHandler.RunGC(ctx)

	var aptHandler http.Handler
	var aptCache *aptcache.Handler
	if cfg.APT.Enabled {
		mirrors := make(map[string][]string, len(cfg.APT.Mirrors))
		for host, origins := range cfg.APT.Mirrors {
			mirrors[host] = append([]string(nil), origins...)
		}
		aptCache, err = aptcache.New(aptcache.Config{
			Prefix: cfg.APT.Prefix, CacheDir: cfg.APT.CacheDir,
			MaxCacheSize:         cfg.APT.MaxCacheSize,
			MetadataTTL:          time.Duration(cfg.APT.MetadataTTL),
			IndexTTL:             time.Duration(cfg.APT.IndexTTL),
			PackageTTL:           time.Duration(cfg.APT.PackageTTL),
			MetadataStaleIfError: time.Duration(cfg.APT.MetadataStaleIfError),
			PackageStaleIfError:  time.Duration(cfg.APT.PackageStaleIfError),
			UpstreamTimeout:      time.Duration(cfg.APT.UpstreamTimeout),
			DialTimeout:          time.Duration(cfg.APT.DialTimeout),
			MaxRetries:           cfg.APT.MaxRetries,
			GCInterval:           time.Duration(cfg.APT.GCInterval),
			Mirrors:              mirrors,
		})
		if err != nil {
			return fmt.Errorf("configure native APT cache: %w", err)
		}
		aptHandler = aptCache
	}

	var gameCDNHandler http.Handler
	var gameCDNCache *gamecdn.Handler
	if cfg.GameCDN.Enabled {
		domains := make([]gamecdn.Domain, 0, len(cfg.GameCDN.Domains))
		for _, d := range cfg.GameCDN.Domains {
			domains = append(domains, gamecdn.Domain{
				Host: d.Host, Upstreams: append([]string(nil), d.Upstreams...),
				Namespace: d.CacheNamespace, QueryMode: d.QueryMode,
				TTL: time.Duration(d.TTL),
			})
		}
		gameCDNCache, err = gamecdn.New(gamecdn.Config{
			Prefix: cfg.GameCDN.Prefix, CacheDir: cfg.GameCDN.CacheDir,
			MaxCacheSize: cfg.GameCDN.MaxCacheSize, MaxObjectSize: cfg.GameCDN.MaxObjectSize,
			TTL: time.Duration(cfg.GameCDN.TTL), StaleIfError: time.Duration(cfg.GameCDN.StaleIfError),
			UpstreamTimeout:  time.Duration(cfg.GameCDN.UpstreamTimeout),
			DialTimeout:      time.Duration(cfg.GameCDN.DialTimeout),
			MaxRetries:       cfg.GameCDN.MaxRetries,
			GCInterval:       time.Duration(cfg.GameCDN.GCInterval),
			AllowPrivate:     cfg.GameCDN.AllowPrivateUpstreams,
			QueryMode:        cfg.GameCDN.QueryMode,
			StripQueryParams: append([]string(nil), cfg.GameCDN.StripQueryParams...),
			PurgeToken:       cfg.GameCDN.PurgeToken,
			Domains:          domains,
		})
		if err != nil {
			return fmt.Errorf("configure native game CDN cache: %w", err)
		}
		gameCDNHandler = gameCDNCache
		go gameCDNCache.RunGC(ctx)
		slog.Info("native game CDN cache enabled", "cache_dir", cfg.GameCDN.CacheDir,
			"max_cache_size", cfg.GameCDN.MaxCacheSize, "domains", len(domains))
	}

	pypiConfig, err := nativePyPIConfig(cfg)
	if err != nil {
		return err
	}
	pypiServer, err := nativepypi.New(pypiConfig)
	if err != nil {
		return fmt.Errorf("configure native PyPI mirror: %w", err)
	}
	pypiServer.Start(ctx)

	cacheAPI := cacheapi.New(cacheapi.Config{
		Auth: authn, OCI: registry.Handler(), OCIConfig: ociCfg,
		APT: aptHandler, APTConfig: cfg.APT, APTPrefix: cfg.APT.Prefix,
		Pacman: pacmanHandler, PacmanConfig: cfg.Pacman,
		PyPI: pypiServer, PyPIPrefix: pypiConfig.PublicPrefix,
	})
	searchPrefix := pypiConfig.SearchPrefix
	var gameCDNMatch func(string) bool
	if gameCDNCache != nil {
		gameCDNMatch = gameCDNCache.MatchHost
	}
	handler := gateway.New(gateway.Routes{
		OCI: registry.Handler(), Pacman: pacmanHandler,
		APT: aptHandler, PyPI: pypiServer, DevPI: pypiServer.SearchHandler(),
		CacheAPI:  cacheAPI,
		GameCDN:   gameCDNHandler,
		APTPrefix: cfg.APT.Prefix, PyPIPrefix: pypiConfig.PublicPrefix,
		DevPIPrefix: searchPrefix, GameCDNPrefix: cfg.GameCDN.Prefix,
		GameCDNHostMatch: gameCDNMatch,
	})

	if aptCache != nil {
		go aptCache.RunGC(ctx)
		slog.Info("native APT cache enabled", "cache_dir", cfg.APT.CacheDir,
			"max_cache_size", cfg.APT.MaxCacheSize, "mirrors", len(cfg.APT.Mirrors))
	}

	srv := &http.Server{
		Addr: cfg.Listen, Handler: handler,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	collector := gc.New(st, ociCfg, slog.Default(), metricsCollector)
	if ociCfg.GCInterval > 0 {
		go collector.CollectForever(ctx)
		slog.Info("OCI garbage collection enabled", "interval", ociCfg.GCInterval, "size_cap", ociCfg.Store.MaxSize)
	} else {
		slog.Info("OCI garbage collection disabled")
	}

	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := st.SaveAccess(); err != nil {
					slog.Warn("could not persist OCI access table", "err", err)
				}
			}
		}
	}()

	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				registry.SweepUploads()
			}
		}
	}()

	if ociCfg.Metrics.Listen != "" {
		mux := http.NewServeMux()
		mux.Handle("/metrics", metricsCollector.Handler())
		go func() {
			slog.Info("metrics listening", "addr", ociCfg.Metrics.Listen)
			if err := http.ListenAndServe(ociCfg.Metrics.Listen, mux); err != nil {
				slog.Error("metrics server stopped", "err", err)
			}
		}()
	}

	errCh := make(chan error, 1)
	go func() {
		slog.Info("gateway listening", "addr", cfg.Listen)
		errCh <- srv.ListenAndServe()
	}()
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		st.Flush()
		return nil
	}
}

func nativePyPIConfig(cfg config.Config) (nativepypi.Config, error) {
	result := nativepypi.DefaultConfig()
	result.PublicPrefix = cfg.PyPI.Prefix
	result.SearchPrefix = cfg.PyPI.SearchPrefix
	result.PublicURL = cfg.PyPI.OutsideURL
	if result.PublicURL == "" && cfg.DevPI.OutsideURL != "" {
		if legacy, err := url.Parse(cfg.DevPI.OutsideURL); err == nil {
			result.PublicURL = legacy.Scheme + "://" + legacy.Host
		}
	}
	if cfg.PyPI.UpstreamIndexURL != "" {
		result.IndexURL = cfg.PyPI.UpstreamIndexURL
	}
	if cfg.PyPI.MetadataURL != "" {
		result.MetadataURL = cfg.PyPI.MetadataURL
	}
	if cfg.PyPI.ArtifactOrigin != "" {
		result.ArtifactOrigin = cfg.PyPI.ArtifactOrigin
	}
	if cfg.PyPI.CacheDir != "" {
		result.CacheDir = cfg.PyPI.CacheDir
	}
	if cfg.PyPI.SearchIndexFile != "" {
		result.SearchIndexFile = cfg.PyPI.SearchIndexFile
	}
	if cfg.PyPI.MaxCacheSize != 0 {
		result.MaxCacheBytes = cfg.PyPI.MaxCacheSize
	}
	if cfg.PyPI.MaxArtifactSize != 0 {
		result.MaxArtifactBytes = cfg.PyPI.MaxArtifactSize
	}
	var err error
	if result.IndexTTL, err = config.Duration(cfg.PyPI.IndexTTL, "5m"); err != nil {
		return result, err
	}
	if result.ProjectTTL, err = config.Duration(cfg.PyPI.ProjectTTL, "15m"); err != nil {
		return result, err
	}
	if result.ArtifactTTL, err = config.Duration(cfg.PyPI.ArtifactTTL, "8760h"); err != nil {
		return result, err
	}
	if result.UpstreamTimeout, err = config.Duration(cfg.PyPI.UpstreamTimeout, "30m"); err != nil {
		return result, err
	}
	if result.SearchRefreshInterval, err = config.Duration(cfg.PyPI.SearchRefreshInterval, "6h"); err != nil {
		return result, err
	}
	if cfg.PyPI.MetadataPerRefresh > 0 {
		result.MetadataPerRefresh = cfg.PyPI.MetadataPerRefresh
	}
	if cfg.PyPI.Retries >= 0 {
		result.Retries = cfg.PyPI.Retries
	}
	return result, nil
}
