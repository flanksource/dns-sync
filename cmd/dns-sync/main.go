// Command dns-sync makes the DNS records in one or more targets match a source.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/flanksource/dns-sync/config"
	"github.com/flanksource/dns-sync/sync"
)

var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

const usageHeader = `dns-sync makes the DNS records in one or more targets match a source.

Zones, sources, targets and record filters are set in a YAML file. A source or
target can be a BIND zone file or a DNS provider such as Cloudflare or Azure DNS.

In cloud targets, dns-sync only changes records it created, which it marks with the
owner set for the zone. Records you remove from the source are only deleted when
sync.delete_orphaned is true. Use -dry-run to preview the changes.

Usage:
  dns-sync [flags]

Flags:
`

const usageFooter = `
Examples:
  # Preview the changes, then apply them once
  dns-sync -config config.yaml -once -dry-run
  dns-sync -config config.yaml -once

  # Keep running, syncing every sync.interval (default 5m)
  dns-sync -config config.yaml

  # Preview a zone file import, using the configs in the repository
  dns-sync -config examples/route53.yaml -once -dry-run
  CF_API_TOKEN=... dns-sync -config examples/cloudflare.yaml -once -dry-run
  dns-sync -config examples/azure.yaml -once -dry-run

Example config (zone file to Cloudflare):
  zones:
    - name: example.com
      owner: dns-sync
      source:
        file:
          path: example.com.zone
        domainFilter:
          filters: ["example.com"]
      targets:
        - cloudflare:
            dns_records_per_page: 100
      record_filter:
        include_types: ["A", "AAAA", "CNAME", "TXT"]

Other targets (zone file to Route53 or Azure DNS):
  - aws:
      zone_type: public
  - azure:
      config_file: /etc/dns-sync/azure.json
      resource_group: dns-resources

Credentials:
  Route53     Standard AWS sources: environment, AWS_PROFILE or an attached role
  Cloudflare  CF_API_TOKEN, or CF_API_KEY and CF_API_EMAIL
  Azure       JSON file named by azure.config_file

Record types each provider supports, and other limitations:
  https://github.com/flanksource/dns-sync#known-limitations
`

func usage() {
	out := flag.CommandLine.Output()
	_, _ = fmt.Fprint(out, usageHeader)
	flag.PrintDefaults()
	_, _ = fmt.Fprint(out, usageFooter)
}

func main() {
	flag.Usage = usage
	var configFile = flag.String("config", "config.yaml", "Path to the YAML configuration `file`")
	var logLevel = flag.String("log-level", "info", "Log `level`: debug, info, warn or error (currently has no effect)")
	var showVersion = flag.Bool("version", false, "Print the version and exit")
	var dryRun = flag.Bool("dry-run", false, "Log the planned changes without applying them")
	var once = flag.Bool("once", false, "Sync once and exit; exits with status 1 if any zone failed")
	flag.Parse()

	if *showVersion {
		fmt.Printf("dns-sync version %s (commit: %s, built: %s)\n", version, commit, date)
		os.Exit(0)
	}

	// Load configuration
	cfg, err := config.Load(*configFile)
	if err != nil {
		log.Fatalf("Failed to load configuration: %v", err)
	}
	if *dryRun {
		cfg.Sync.DryRun = true
	}

	// Setup logging
	setupLogging(*logLevel)

	// Initialize synchronizer
	syncer := sync.NewSynchronizer(*cfg)

	// Start the synchronizer
	log.Println("Starting DNS synchronizer...")
	if *once {
		if _, err := syncer.Once(context.Background()); err != nil {
			log.Fatalf("Synchronizer failed: %v", err)
		}
	} else {
		// Setup graceful shutdown
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Handle OS signals
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

		go func() {
			sig := <-sigCh
			log.Printf("Received signal %v, shutting down gracefully...", sig)
			cancel()
		}()
		if err := syncer.Start(ctx); err != nil {
			log.Fatalf("Synchronizer failed: %v", err)
		}
		log.Println("DNS synchronizer stopped")
	}

}

func setupLogging(level string) {
	// Configure logging based on level
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	switch level {
	case "debug":
		// Enable debug logging
	case "info":
		// Default info logging
	case "warn":
		// Warning and above
	case "error":
		// Error only
	default:
		log.Printf("Unknown log level: %s, using info", level)
	}
}
