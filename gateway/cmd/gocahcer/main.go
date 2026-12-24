// Command gocahcer exports and imports OCI, APT, Pacman and PyPI cache archives.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/arkan/regproxy/gateway/internal/cachearchive"
	"github.com/arkan/regproxy/gateway/internal/config"
	ociconfig "github.com/arkan/regproxy/internal/config"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "gocahcer:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: gocahcer <export|import> [options]")
	}
	switch args[0] {
	case "export":
		return runExport(args[1:])
	case "import":
		return runImport(args[1:])
	case "help", "-h", "--help":
		printUsage(os.Stdout)
		return nil
	default:
		return fmt.Errorf("unknown command %q (expected export or import)", args[0])
	}
}

func runExport(args []string) error {
	flags := flag.NewFlagSet("export", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	output := flags.String("o", "", "output .tar.gz file (or .tar with --no-gz)")
	configPath := flags.String("config", "/etc/gocache/gocache.yaml", "unified gateway configuration")
	noGzip := flags.Bool("no-gz", false, "write a plain .tar archive without gzip compression")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *output == "" {
		return errors.New("export requires -o <FILE_NAME.tar.gz> (or -o <FILE_NAME.tar with --no-gz)")
	}
	if *noGzip && !strings.HasSuffix(strings.ToLower(*output), ".tar") {
		return errors.New("--no-gz output must end in .tar")
	}
	if !*noGzip && !strings.HasSuffix(strings.ToLower(*output), ".tar.gz") {
		return errors.New("gzip export output must end in .tar.gz")
	}
	selected := map[string]bool{"oci": true, "apt": true, "pacman": true, "pip": true, "gamecdn": true}
	if flags.NArg() > 0 {
		selected = make(map[string]bool)
		for _, name := range flags.Args() {
			switch name {
			case "oci", "apt", "pacman", "pip", "gamecdn":
				selected[name] = true
			default:
				return fmt.Errorf("unsupported cache %q; supported caches are oci, apt, pacman, pip and gamecdn", name)
			}
		}
	}
	components, err := loadComponents(*configPath, selected)
	if err != nil {
		return err
	}
	absolute, err := filepath.Abs(*output)
	if err != nil {
		return err
	}
	for _, component := range components {
		root, _ := filepath.Abs(component.Root)
		rel, relErr := filepath.Rel(root, absolute)
		if relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return fmt.Errorf("output archive must not be stored inside the %s cache directory", component.Name)
		}
	}
	if err := os.MkdirAll(filepath.Dir(absolute), 0750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(absolute), ".gocahcer-export-*.part")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := cachearchive.Export(tmp, components, !*noGzip); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, absolute); err != nil {
		return err
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return err
	}
	fmt.Printf("Exported %s (%d bytes)\n", absolute, info.Size())
	return nil
}

func runImport(args []string) error {
	flags := flag.NewFlagSet("import", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "/etc/gocache/gocache.yaml", "unified gateway configuration")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("usage: gocahcer import [-config <CONFIG_PATH>] <FILE_PATH>")
	}
	components, err := loadComponents(*configPath, map[string]bool{
		"oci": true, "apt": true, "pacman": true, "pip": true, "gamecdn": true,
	})
	if err != nil {
		return err
	}
	file, err := os.Open(flags.Arg(0))
	if err != nil {
		return err
	}
	defer file.Close()
	if err := cachearchive.Import(file, components); err != nil {
		return err
	}
	fmt.Printf("Imported cache archive %s\n", flags.Arg(0))
	return nil
}

func loadComponents(configPath string, selected map[string]bool) ([]cachearchive.Component, error) {
	cfg, err := config.LoadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("load gateway config: %w", err)
	}
	oci, err := ociconfig.LoadFileOrEnv(cfg.OCI.ConfigFile)
	if err != nil {
		return nil, fmt.Errorf("load OCI config: %w", err)
	}
	all := []cachearchive.Component{
		{Name: "oci", Root: oci.Store.Root},
		{Name: "apt", Root: cfg.APT.CacheDir},
		{Name: "pacman", Root: cfg.Pacman.CacheDir},
		{Name: "pip", Root: cfg.PyPI.CacheDir},
		{Name: "gamecdn", Root: cfg.GameCDN.CacheDir},
	}
	result := make([]cachearchive.Component, 0, len(selected))
	for _, component := range all {
		if selected[component.Name] {
			result = append(result, component)
		}
	}
	return result, nil
}

func printUsage(out io.Writer) {
	fmt.Fprintln(out, "gocahcer - portable cache migration")
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "Commands:")
	fmt.Fprintln(out, "  gocahcer export -o <FILE_NAME.tar.gz> [--no-gz] [oci apt pacman pip gamecdn]")
	fmt.Fprintln(out, "  gocahcer import [-config <CONFIG_PATH>] <FILE_PATH>")
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "Export defaults to all caches: OCI, APT, Pacman, pip/PyPI and game CDN.")
	fmt.Fprintln(out, "Append cache names after the options to select specific components.")
	fmt.Fprintln(out, "Use --no-gz with a .tar output filename to skip gzip compression.")
	fmt.Fprintln(out, "Use -config <PATH> to select the unified gateway configuration.")
}
