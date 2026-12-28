package sync

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	dbcontext "github.com/flanksource/commons-db/context"
	"github.com/flanksource/commons/properties"
	"github.com/flanksource/dns-sync/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tokenFor returns an unsigned JWT, as a projected service account token would hold.
func tokenFor(subject string) string {
	encode := base64.RawURLEncoding.EncodeToString
	return encode([]byte(`{"alg":"HS256"}`)) + "." + encode([]byte(`{"sub":"`+subject+`"}`)) + "." + encode([]byte("signature"))
}

// allowTokensIn lets token files be in dir. commons-db reads properties once, so its
// copy has to be dropped when they change.
func allowTokensIn(t *testing.T, dir string) {
	ctx := dbcontext.NewContext(t.Context())
	properties.Set("envvar.oidc.token.dirs", dir)
	ctx.ClearCache()
	t.Cleanup(func() {
		properties.Unset("envvar.oidc.token.dirs")
		ctx.ClearCache()
	})
}

// TestCloudflareWithExchangedToken runs the setup for a gateway that only takes
// short-lived tokens: each one stops working as soon as the next is issued.
func TestCloudflareWithExchangedToken(t *testing.T) {
	fake, base := startCloudflare(t, "www.example.com. IN A 192.0.2.80\n")
	fake.noList = true
	gateway := httptest.NewServer(http.StripPrefix("/dns-sync", fake))
	t.Cleanup(gateway.Close)

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "access")
	allowTokensIn(t, dir)
	subject := tokenFor("first")
	require.NoError(t, os.WriteFile(tokenFile, []byte(subject), 0o600))

	issued, refuse := 0, false
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if refuse {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":"invalid_grant"}`)
			return
		}
		assert.Equal(t, "urn:ietf:params:oauth:grant-type:token-exchange", r.FormValue("grant_type"))
		assert.Equal(t, subject, r.FormValue("subject_token"))
		assert.Equal(t, "dns-sync", r.FormValue("audience"))
		issued++
		fake.token = fmt.Sprint("access-", issued)
		// Tokens are replaced a minute before they expire, so this one lasts a second.
		_, _ = fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","issued_token_type":"urn:ietf:params:oauth:token-type:access_token","expires_in":61}`, fake.token)
	}))
	t.Cleanup(broker.Close)

	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, `
zones:
  - name: example.com
    owner: test
    source:
      file: {path: %s}
      recordFilter: {zoneids: [z1]}
    targets:
      - cloudflare:
          base_url: %s/dns-sync/client/v4
          api_token:
            valueFrom:
              oidc:
                identity: {serviceAccount: {tokenFile: %s}}
                exchange: {tokenURL: %s/token, audience: dns-sync}
`, base.Zones[0].Source.File.Path, gateway.URL, tokenFile, broker.URL), 0o600))
	cfg, err := config.Load(path)
	require.NoError(t, err)

	syncOnce(t, cfg)
	assert.Equal(t, []string{wwwRecord}, fake.state("z1", false))
	assert.Equal(t, 1, issued)

	// Kubernetes replaces the projected token too.
	subject = tokenFor("second")
	require.NoError(t, os.WriteFile(tokenFile, []byte(subject), 0o600))
	time.Sleep(1100 * time.Millisecond)
	setZone(t, cfg, "www.example.com. IN A 192.0.2.81\n")
	syncOnce(t, cfg)
	assert.Equal(t, []string{newWWWRecord}, fake.state("z1", false))
	assert.Equal(t, 2, issued, "an expired token must be exchanged again")

	refuse = true
	time.Sleep(1100 * time.Millisecond)
	writes := fake.writes
	err = syncError(t, cfg)
	require.ErrorContains(t, err, "failed to resolve api_token")
	assert.NotContains(t, err.Error(), subject, "tokens must stay out of errors")
	assert.Equal(t, writes, fake.writes)
}
