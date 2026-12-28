package providers

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/flanksource/dns-sync/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	"sigs.k8s.io/external-dns/endpoint"
)

func TestExampleConfigs(t *testing.T) {
	for file, target := range map[string]string{
		"route53.yaml":    "AWS",
		"cloudflare.yaml": "Cloudflare",
		"azure.yaml":      "Azure{sub=00000000-0000-0000-0000-000000000000}",
	} {
		t.Run(file, func(t *testing.T) {
			data, err := fs.ReadFile(os.DirFS("../../examples"), file)
			require.NoError(t, err)

			var cfg config.Config
			decoder := yaml.NewDecoder(bytes.NewReader(data))
			decoder.KnownFields(true)
			require.NoError(t, decoder.Decode(&cfg))
			require.Len(t, cfg.Zones, 1)

			zone := cfg.Zones[0]
			require.Len(t, zone.Targets, 1)
			assert.Equal(t, target, zone.Targets[0].String())
			assert.Equal(t, []string{zone.Name}, zone.Source.DomainFilter.Filters, "target must be scoped to the synced zone")
			assert.NotEmpty(t, zone.Owner)
			assert.NotEmpty(t, zone.RecordFilter.IncludeTypes)
			assert.NotContains(t, zone.RecordFilter.IncludeTypes, "NS", "must not replace the target's delegation records")

			source := NewFileProvider(config.FileProviderConfig{Path: filepath.Join("../..", zone.Source.File.Path)}, &zone.Source.DomainFilter)
			records, err := source.Records(context.Background())
			require.NoError(t, err)
			assert.Len(t, records, 9)

			seen := map[string]bool{}
			for _, record := range records {
				assert.True(t, zone.Source.DomainFilter.Match(record.DNSName), record.DNSName)
				key := record.DNSName + " " + record.RecordType
				assert.False(t, seen[key] && record.RecordType == endpoint.RecordTypeTXT, "%s has multiple values, which Azure does not support", key)
				seen[key] = true
			}
		})
	}
}
