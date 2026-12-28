package sync

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/flanksource/dns-sync/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"
)

type endpoints = []*endpoint.Endpoint

func record(name, recordType string, targets ...string) *endpoint.Endpoint {
	return endpoint.NewEndpointWithTTL(name, recordType, 300, targets...)
}

func TestCalculate(t *testing.T) {
	desired := mergeRecords(endpoints{
		record("new.example.com", "A", "192.0.2.1"),
		record("www.example.com", "A", "192.0.2.80"),
		record("www.example.com", "A", "192.0.2.81"),
		record("same.example.com", "AAAA", "2001:db8::1"),
		record("txt.example.com", "TXT", "a"),
		record("txt.example.com", "TXT", "b"),
	})
	www := record("www.example.com", "A", "192.0.2.80")
	same := record("SAME.example.com", "AAAA", "2001:DB8:0::1")
	txt := record("txt.example.com", "TXT", `"b"`, `"c"`)
	orphan := record("orphan.example.com", "A", oldIP)
	unmanaged := record("unmanaged.example.com", "NS", "ns.example.com")
	in := planInput{
		desired:  desired,
		existing: endpoints{www, same, txt, orphan, unmanaged},
		managed:  func(e *endpoint.Endpoint) bool { return e != unmanaged },
	}

	want := &plan.Changes{
		Create:    endpoints{record("new.example.com", "A", "192.0.2.1")},
		UpdateOld: endpoints{www, txt},
		UpdateNew: endpoints{
			record("www.example.com", "A", "192.0.2.80", "192.0.2.81"),
			record("txt.example.com", "TXT", "a", `"b"`),
		},
	}
	assert.Equal(t, targetPlan{records: want}, calculate(in))
	in.deleteOrphaned = true
	want.Delete = endpoints{orphan}
	assert.Equal(t, targetPlan{records: want}, calculate(in))
}

func TestMarksRoundTrip(t *testing.T) {
	owner := &ownership{owner: "me"}
	for _, r := range (endpoints{record(zoneName, "TXT", "x"), record("*.example.com", "CNAME", "x"), record("_sip._tcp.example.com", "SRV", "x")}) {
		mark := owner.newMark(r)
		marks, others := splitMarks("me", endpoints{mark})
		assert.Empty(t, others)
		assert.True(t, marks.owns(keyOf(r)), mark.DNSName)
		assert.True(t, zoneScope(&config.ZoneConfig{Name: zoneName}).Match(mark.DNSName), "%s must be in the zone", mark.DNSName)
	}
}

func TestDropUnsupportedAzureTXT(t *testing.T) {
	kept := record("www.example.com", "A", "192.0.2.80", "192.0.2.81")
	multi := record(zoneName, "TXT", "a", "b")
	desired, dropped, errs := dropUnsupported(config.ProviderConfig{Azure: &config.AzureProviderConfig{}}, endpoints{kept, multi})
	assert.Equal(t, endpoints{kept}, desired)
	assert.Equal(t, map[recordKey]bool{keyOf(multi): true}, dropped)
	require.Len(t, errs, 1)
	assert.ErrorContains(t, errs[0], "skipped example.com TXT")
}

func TestSyncIsLimitedToZoneAndSourceErrorsAreReported(t *testing.T) {
	target := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(target, []byte("other.org. 300 IN A 192.0.2.1\nold.example.com. 300 IN A 192.0.2.2\n"), 0o600))
	cfg := zoneConfig(t, "a.example.com. 300 IN A 192.0.2.3\n", config.ProviderConfig{File: &config.FileProviderConfig{Path: target}})

	changes, err := NewSynchronizer(*cfg).Once(context.Background())
	require.NoError(t, err)
	assert.Equal(t, endpoints{{DNSName: "old.example.com", RecordType: "A", RecordTTL: 300, Targets: endpoint.Targets{"192.0.2.2"}}},
		changes[zoneName][cfg.Zones[0].Targets[0]].Delete)
	data, err := os.ReadFile(target) // #nosec G304
	require.NoError(t, err)
	assert.Contains(t, string(data), "other.org.")
	assert.NotContains(t, string(data), markPrefix, "files are not shared and need no marks")

	cfg.Zones[0].Source.File.Path += ".missing"
	assert.ErrorContains(t, syncError(t, cfg), "failed to open zone file")

	cfg.Zones[0].Source.ProviderConfig = config.ProviderConfig{}
	assert.ErrorContains(t, syncError(t, cfg), "failed to get source provider")
}

func TestHealth(t *testing.T) {
	h := &health{staleAfter: time.Minute}
	h.record([]string{zoneName})
	response := httptest.NewRecorder()
	h.ServeHTTP(response, nil)
	assert.Equal(t, http.StatusOK, response.Code, "a failed sync must not restart the pod")
	assert.Contains(t, response.Body.String(), `"failed_zones":["example.com"]`)

	h.lastSync = time.Now().Add(-time.Hour)
	response = httptest.NewRecorder()
	h.ServeHTTP(response, nil)
	assert.Equal(t, http.StatusServiceUnavailable, response.Code)
}

func TestStartServesHealthAndStopsCleanly(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	cfg := zoneConfig(t, "a.example.com. IN A 192.0.2.3\n", config.ProviderConfig{InMemory: &config.InMemoryProviderConfig{Zones: []string{zoneName}}})
	cfg.MetricsAddress = address
	cfg.Sync.Interval = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- NewSynchronizer(*cfg).Start(ctx) }()

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		response, err := http.Get("http://" + address + "/health")
		if !assert.NoError(c, err) {
			return
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		assert.NoError(c, err)
		assert.Contains(c, string(body), `"status":"ok"`)
	}, 5*time.Second, 20*time.Millisecond)
	cancel()
	require.NoError(t, <-done)
}
