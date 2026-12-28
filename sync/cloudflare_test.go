package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/flanksource/commons-db/types"
	"github.com/flanksource/dns-sync/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/external-dns/endpoint"
)

const (
	wwwRecord    = "www.example.com A 192.0.2.80"
	newWWWRecord = "www.example.com A 192.0.2.81"
	wwwMark      = "_dns-sync-a.www.example.com"
)

// fakeCloudflare rejects duplicate records and CNAME conflicts like the real API.
type fakeCloudflare struct {
	t       *testing.T
	records map[string][]map[string]any
	nextID  int
	writes  int
	token   string
	// reject fails the creation of matching records, given as "name type".
	reject string
	// noList fails the test when zones are listed instead of read by ID.
	noList bool
}

func (f *fakeCloudflare) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	assert.Equal(f.t, "Bearer "+f.token, r.Header.Get("Authorization"))
	w.Header().Set("Content-Type", "application/json")
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/client/v4/"), "/")
	reply := func(result any) {
		assert.NoError(f.t, json.NewEncoder(w).Encode(map[string]any{
			"success": true, "result": result, "result_info": map[string]any{"page": 1, "total_pages": 1},
		}))
	}
	if r.Method == http.MethodGet && r.URL.Query().Get("page") > "1" {
		reply([]any{})
		return
	}
	if len(parts) == 1 {
		assert.False(f.t, f.noList, "zones must not be listed")
		reply([]map[string]any{{"id": "z1", nameField: zoneName}, {"id": "z2", nameField: "other.org"}})
		return
	}
	zone := parts[1]
	if len(parts) == 2 {
		reply(map[string]any{"id": zone, nameField: zoneName})
		return
	}
	if r.Method == http.MethodGet {
		reply(append([]map[string]any{}, f.records[zone]...))
		return
	}

	f.writes++
	var body map[string]any
	if r.Method != http.MethodDelete {
		assert.NoError(f.t, json.NewDecoder(r.Body).Decode(&body))
	}
	switch r.Method {
	case http.MethodPost:
		if f.reject == fmt.Sprintf("%v %v", body[nameField], body["type"]) || f.conflicts(zone, body) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"success":false,"errors":[{"code":81058,"message":"rejected"}]}`)
			return
		}
		f.nextID++
		body["id"] = fmt.Sprint("r", f.nextID)
		f.records[zone] = append(f.records[zone], body)
	case http.MethodDelete:
		f.records[zone] = slices.DeleteFunc(f.records[zone], func(e map[string]any) bool { return e["id"] == parts[3] })
	default:
		for _, existing := range f.records[zone] {
			if existing["id"] == parts[3] {
				for k, v := range body {
					existing[k] = v
				}
			}
		}
	}
	reply(body)
}

func (f *fakeCloudflare) conflicts(zone string, body map[string]any) bool {
	return slices.ContainsFunc(f.records[zone], func(e map[string]any) bool {
		return e[nameField] == body[nameField] && (e["type"] == body["type"] && e["content"] == body["content"] ||
			(e["type"] == "CNAME") != (body["type"] == "CNAME"))
	})
}

func (f *fakeCloudflare) add(zone, name, recordType, content string) {
	f.nextID++
	f.records[zone] = append(f.records[zone], map[string]any{
		"id": fmt.Sprint("r", f.nextID), nameField: name, "type": recordType, "content": content, "ttl": 1,
	})
}

// state returns the marks, or the records that are not marks and not foreign.
func (f *fakeCloudflare) state(zone string, marks bool) []string {
	out := []string{}
	for _, r := range f.records[zone] {
		name := fmt.Sprint(r[nameField])
		if strings.HasPrefix(name, markPrefix) == marks && !strings.HasPrefix(name, "foreign") {
			out = append(out, strings.TrimSuffix(fmt.Sprintf("%s %v %v", name, r["type"], r["content"]), " TXT heritage=external-dns,external-dns/owner=test"))
		}
	}
	slices.Sort(out)
	return out
}

func (f *fakeCloudflare) foreign() string {
	var out []map[string]any
	for _, r := range f.records["z1"] {
		if strings.HasPrefix(fmt.Sprint(r[nameField]), "foreign") {
			out = append(out, r)
		}
	}
	data, err := json.Marshal(append(out, f.records["z2"]...))
	require.NoError(f.t, err)
	return string(data)
}

func startCloudflare(t *testing.T, zone string) (*fakeCloudflare, *config.Config) {
	t.Helper()
	fake := &fakeCloudflare{t: t, token: "first", records: map[string][]map[string]any{}}
	for i := range 50 {
		fake.add("z1", fmt.Sprintf("foreign%d.example.com", i), []string{"A", "TXT"}[i%2], fmt.Sprintf("192.0.2.%d", i))
	}
	fake.add("z2", "other.org", "A", oldIP)
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	cfg := zoneConfig(t, zone, config.ProviderConfig{Cloudflare: &config.CloudflareProviderConfig{
		BaseURL:  server.URL + "/client/v4",
		APIToken: &types.EnvVar{ValueStatic: fake.token},
	}})
	before := fake.foreign()
	t.Cleanup(func() { assert.Equal(t, before, fake.foreign(), "records of others must never change") })
	return fake, cfg
}

func syncError(t *testing.T, cfg *config.Config) error {
	t.Helper()
	_, err := NewSynchronizer(*cfg).Once(context.Background())
	return err
}

func TestCloudflareSync(t *testing.T) {
	fake, cfg := startCloudflare(t, cloudZone+"*.w IN A 192.0.2.7\n")
	t.Setenv("CF_API_TOKEN", "unrelated")
	cfg.Zones[0].Targets[0].Cloudflare.Proxied = true

	cfg.Sync.DryRun = true
	syncOnce(t, cfg)
	assert.Zero(t, fake.writes, "dry run must not write")

	cfg.Sync.DryRun = false
	syncOnce(t, cfg)
	assert.Equal(t, []string{
		"*.w.example.com A 192.0.2.7",
		"c.example.com CNAME www.example.com",
		"example.com A 192.0.2.1",
		`example.com TXT say "hi"; ok`,
		"example.com TXT v=spf1 -all",
		wwwRecord,
		newWWWRecord,
	}, fake.state("z1", false))
	assert.Equal(t, []string{
		"_dns-sync-a._wildcard.w.example.com",
		"_dns-sync-a.example.com",
		wwwMark,
		"_dns-sync-cname.c.example.com",
		"_dns-sync-txt.example.com",
	}, fake.state("z1", true))
	for _, r := range fake.records["z1"] {
		if r["proxied"] != nil {
			assert.Equal(t, r["type"] != endpoint.RecordTypeTXT, r["proxied"], "%v %v", r[nameField], r["type"])
		}
	}
	assert.Equal(t, "unrelated", os.Getenv("CF_API_TOKEN"), "the environment must be restored")

	writes := fake.writes
	fake.token = "rotated"
	cfg.Zones[0].Targets[0].Cloudflare.APIToken.ValueStatic = fake.token
	syncOnce(t, cfg)
	assert.Equal(t, writes, fake.writes, "a repeated sync must not write")

	setZone(t, cfg, "$ORIGIN example.com.\n@ IN A 192.0.2.1\nwww IN A 192.0.2.81\nwww IN A 192.0.2.82\nc IN A 192.0.2.3\n")
	syncOnce(t, cfg)
	assert.Equal(t, []string{
		"c.example.com A 192.0.2.3",
		"example.com A 192.0.2.1",
		newWWWRecord,
		"www.example.com A 192.0.2.82",
	}, fake.state("z1", false))
	assert.Equal(t, []string{"_dns-sync-a.c.example.com", "_dns-sync-a.example.com", wwwMark}, fake.state("z1", true))
}

func TestCloudflareConflictsAreLeftAlone(t *testing.T) {
	fake, cfg := startCloudflare(t, `$ORIGIN example.com.
foreign0 IN A     192.0.2.200
foreign2 IN CNAME www.example.com.
taken    IN A     192.0.2.201
www      IN A     192.0.2.80
@        IN MX    10 mail.example.com.
`)
	fake.add("z1", "_dns-sync-a.taken.example.com", "TXT", "something else")
	err := syncError(t, cfg)
	assert.ErrorContains(t, err, "foreign0.example.com A: already exists and is not owned by test")
	assert.ErrorContains(t, err, "foreign2.example.com CNAME: a CNAME cannot share a name with the existing A record")
	assert.ErrorContains(t, err, "skipped example.com MX")
	assert.ErrorContains(t, err, "taken.example.com A: the name of its ownership mark")
	assert.Equal(t, []string{wwwRecord}, fake.state("z1", false), "the rest must go on")

	cfg.Zones[0].Owner = "someone-else"
	setZone(t, cfg, "www.example.com. IN A 192.0.2.99\n")
	assert.ErrorContains(t, syncError(t, cfg), "www.example.com A: already exists and is not owned by someone-else")
	assert.Equal(t, []string{wwwRecord}, fake.state("z1", false))
}

func TestCloudflareRecoversFromPartialFailure(t *testing.T) {
	fake, cfg := startCloudflare(t, "www.example.com. IN A 192.0.2.80\n")

	fake.reject = "_dns-sync-a.www.example.com TXT"
	require.Error(t, syncError(t, cfg))
	assert.Empty(t, fake.state("z1", false), "no record without its mark")

	fake.reject = "www.example.com A"
	require.Error(t, syncError(t, cfg))
	assert.Empty(t, fake.state("z1", false))
	assert.Equal(t, []string{wwwMark}, fake.state("z1", true))

	fake.reject = ""
	syncOnce(t, cfg)
	assert.Equal(t, []string{wwwRecord}, fake.state("z1", false), "the next sync must finish the job")

	fake.records["z1"] = slices.DeleteFunc(fake.records["z1"], func(e map[string]any) bool { return e[nameField] == "www.example.com" })
	setZone(t, cfg, "new.example.com. IN A 192.0.2.81\n")
	syncOnce(t, cfg)
	assert.Equal(t, []string{"_dns-sync-a.new.example.com"}, fake.state("z1", true), "a mark without a record must be removed")
}

func TestCloudflareDeletionLimits(t *testing.T) {
	fake, cfg := startCloudflare(t, "a.example.com. IN A 192.0.2.1\nb.example.com. IN A 192.0.2.1\nkeep.example.com. IN A 192.0.2.1\n")
	syncOnce(t, cfg)
	writes := fake.writes

	setZone(t, cfg, "; empty\n")
	assert.ErrorContains(t, syncError(t, cfg), "refusing to sync an empty zone")

	setZone(t, cfg, "keep.example.com. IN A 192.0.2.2\n")
	limit := 1
	cfg.Sync.MaxDeletes = &limit
	assert.ErrorContains(t, syncError(t, cfg), "refusing to delete 2 record sets, sync.max_deletes is 1")
	assert.Equal(t, writes, fake.writes, "a refused sync must not write")

	limit = 2
	syncOnce(t, cfg)
	assert.Equal(t, []string{"keep.example.com A 192.0.2.2"}, fake.state("z1", false))
}

func TestCloudflareCredentialErrors(t *testing.T) {
	_, cfg := startCloudflare(t, "www.example.com. IN A 192.0.2.80\n")
	cfg.Zones[0].Targets[0].Cloudflare.APIToken = &types.EnvVar{ValueFrom: &types.EnvVarSource{}}
	assert.ErrorContains(t, syncError(t, cfg), "api_token is set but resolved to an empty value")

	cfg.Zones[0].Targets[0].Cloudflare.CustomHostnames = true
	assert.ErrorContains(t, syncError(t, cfg), "custom_hostnames cannot be used with base_url")
}

func TestCloudflareWithOnlyAZoneID(t *testing.T) {
	fake, cfg := startCloudflare(t, "www.example.com. IN A 192.0.2.80\n")
	fake.noList = true
	cfg.Zones[0].Source.RecordFilter.ZoneIDs = []string{"z1"}
	syncOnce(t, cfg)
	assert.Equal(t, []string{wwwRecord}, fake.state("z1", false))
}
