package providers

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flanksource/dns-sync/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"
)

func TestTXTRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "zone")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	file := NewFileProvider(config.FileProviderConfig{Path: path}, &endpoint.DomainFilter{})

	values := endpoint.Targets{"v=spf1 -all", `say "hi" \ ok; é`, strings.Repeat("k", 600)}
	for _, value := range values {
		assert.Equal(t, value, UnquoteTXT(quoteTXT(value)))
	}
	assert.Equal(t, `"a\303\251"`, quoteTXT("aé"))
	assert.Equal(t, "ab", UnquoteTXT(`"a" "b"`))
	assert.Equal(t, `"open`, UnquoteTXT(`"open`))

	record := &endpoint.Endpoint{DNSName: testDomain, RecordType: endpoint.RecordTypeTXT, RecordTTL: 300, Targets: values}
	require.NoError(t, file.ApplyChanges(context.Background(), &plan.Changes{Create: []*endpoint.Endpoint{record}}))
	records, err := file.Records(context.Background())
	require.NoError(t, err)
	var got endpoint.Targets
	for _, r := range records {
		got = append(got, r.Targets...)
	}
	assert.Equal(t, values, got)

	require.NoError(t, file.ApplyChanges(context.Background(), &plan.Changes{Delete: []*endpoint.Endpoint{record}}))
	records, err = file.Records(context.Background())
	require.NoError(t, err)
	assert.Empty(t, records)
}
