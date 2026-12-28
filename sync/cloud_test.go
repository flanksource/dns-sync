package sync

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/flanksource/dns-sync/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/external-dns/endpoint"
)

const (
	zoneName  = "example.com"
	nameField = "name"
	oldIP     = "192.0.2.9"
)

const cloudZone = `$ORIGIN example.com.
@    IN A     192.0.2.1
www  IN A     192.0.2.80
www  IN A     192.0.2.81
c    IN CNAME www.example.com.
@    IN TXT   "v=spf1 -all"
@    IN TXT   "say \"hi\"; ok"
`

func zoneConfig(t *testing.T, zone string, target config.ProviderConfig) *config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "zone")
	require.NoError(t, os.WriteFile(path, []byte(zone), 0o600))
	return &config.Config{
		Sync: config.SyncConfig{RecordTTL: 300, DeleteOrphaned: true},
		Zones: []*config.ZoneConfig{{
			Name:    zoneName,
			Owner:   "test",
			Source:  config.SourceConfig{ProviderConfig: config.ProviderConfig{File: &config.FileProviderConfig{Path: path}}},
			Targets: []config.TargetConfig{{ProviderConfig: target}},
		}},
	}
}

func syncOnce(t *testing.T, cfg *config.Config) {
	t.Helper()
	_, err := NewSynchronizer(*cfg).Once(context.Background())
	require.NoError(t, err)
}

func setZone(t *testing.T, cfg *config.Config, zone string) {
	t.Helper()
	require.NoError(t, os.WriteFile(cfg.Zones[0].Source.File.Path, []byte(zone), 0o600))
}

type rrValue struct{ Value string }

type rrset struct {
	Name   string
	Type   string
	TTL    int
	Values []rrValue `xml:"ResourceRecords>ResourceRecord"`
}

// fakeRoute53 rejects a CREATE of an existing set, a DELETE that is not an exact
// match, and unquoted TXT values, like the real API.
type fakeRoute53 struct {
	t       *testing.T
	records []rrset
	writes  int
}

func (f *fakeRoute53) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	assert.Contains(f.t, r.Header.Get("Authorization"), "Credential=test-key/")
	w.Header().Set("Content-Type", "text/xml")
	switch {
	case r.Method == http.MethodPost:
		f.writes++
		var batch struct {
			Changes []struct {
				Action            string
				ResourceRecordSet rrset
			} `xml:"ChangeBatch>Changes>Change"`
		}
		assert.NoError(f.t, xml.NewDecoder(r.Body).Decode(&batch))
		for _, change := range batch.Changes {
			set := change.ResourceRecordSet
			set.Name = strings.TrimSuffix(set.Name, ".") + "."
			i := slices.IndexFunc(f.records, func(e rrset) bool { return e.Name == set.Name && e.Type == set.Type })
			assert.False(f.t, change.Action == "CREATE" && i != -1, "%s already exists", set.Name)
			if set.Type == endpoint.RecordTypeTXT {
				for _, v := range set.Values {
					assert.True(f.t, strings.HasPrefix(v.Value, `"`), "TXT must be quoted: %s", v.Value)
				}
			}
			if change.Action == "DELETE" {
				if assert.NotEqual(f.t, -1, i) {
					assert.Equal(f.t, f.records[i], set, "DELETE must match exactly")
				}
			}
			if i != -1 {
				f.records = slices.Delete(f.records, i, i+1)
			}
			if change.Action != "DELETE" {
				f.records = append(f.records, set)
			}
		}
		_, _ = fmt.Fprint(w, `<ChangeResourceRecordSetsResponse><ChangeInfo><Id>c</Id><Status>INSYNC</Status><SubmittedAt>2025-01-01T00:00:00Z</SubmittedAt></ChangeInfo></ChangeResourceRecordSetsResponse>`)
	case strings.HasSuffix(strings.TrimSuffix(r.URL.Path, "/"), "/rrset"):
		assert.NoError(f.t, xml.NewEncoder(w).Encode(struct {
			XMLName  xml.Name `xml:"ListResourceRecordSetsResponse"`
			Sets     []rrset  `xml:"ResourceRecordSets>ResourceRecordSet"`
			More     bool     `xml:"IsTruncated"`
			MaxItems int
		}{Sets: f.records, MaxItems: 300}))
	default:
		_, _ = fmt.Fprint(w, `<ListHostedZonesResponse><HostedZones><HostedZone><Id>/hostedzone/Z1</Id><Name>example.com.</Name><CallerReference>x</CallerReference></HostedZone></HostedZones><IsTruncated>false</IsTruncated><MaxItems>100</MaxItems></ListHostedZonesResponse>`)
	}
}

func (f *fakeRoute53) state(marks bool) []string {
	var out []string
	for _, r := range f.records {
		var values []string
		for _, v := range r.Values {
			values = append(values, v.Value)
		}
		slices.Sort(values)
		if strings.HasPrefix(r.Name, markPrefix) != marks {
			continue
		}
		out = append(out, fmt.Sprintf("%s %s %d %s", r.Name, r.Type, r.TTL, strings.Join(values, ",")))
	}
	slices.Sort(out)
	return out
}

func TestRoute53Sync(t *testing.T) {
	fake := &fakeRoute53{t: t, records: []rrset{{Name: "old.example.com.", Type: "A", TTL: 60, Values: []rrValue{{oldIP}}}}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	none := filepath.Join(t.TempDir(), "none")
	for k, v := range map[string]string{
		"AWS_ENDPOINT_URL_ROUTE_53": server.URL, "AWS_ACCESS_KEY_ID": "test-key", "AWS_SECRET_ACCESS_KEY": "test",
		"AWS_CONFIG_FILE": none, "AWS_SHARED_CREDENTIALS_FILE": none, "AWS_PROFILE": "", "AWS_REGION": "", "AWS_DEFAULT_REGION": "",
	} {
		t.Setenv(k, v)
	}

	cfg := zoneConfig(t, cloudZone+"@ IN MX 10 mail.example.com.\n", config.ProviderConfig{AWS: &config.AWSProviderConfig{}})
	syncOnce(t, cfg)
	assert.Equal(t, []string{
		"c.example.com. CNAME 300 www.example.com",
		"example.com. A 300 192.0.2.1",
		"example.com. MX 300 10 mail.example.com",
		`example.com. TXT 300 "say \"hi\"; ok","v=spf1 -all"`,
		"old.example.com. A 60 192.0.2.9",
		"www.example.com. A 300 192.0.2.80,192.0.2.81",
	}, fake.state(false))

	writes := fake.writes
	syncOnce(t, cfg)
	assert.Equal(t, writes, fake.writes, "a repeated sync must not write")

	cfg.Sync.RecordTTL = 600
	setZone(t, cfg, "$ORIGIN example.com.\nwww IN A 192.0.2.81\nc IN A 192.0.2.3\n")
	syncOnce(t, cfg)
	assert.Equal(t, []string{"c.example.com. A 600 192.0.2.3", "old.example.com. A 60 192.0.2.9", "www.example.com. A 600 192.0.2.81"}, fake.state(false))
	assert.Equal(t, []string{
		`_dns-sync-a.c.example.com. TXT 300 "heritage=external-dns,external-dns/owner=test"`,
		`_dns-sync-a.www.example.com. TXT 300 "heritage=external-dns,external-dns/owner=test"`,
	}, fake.state(true))
}
