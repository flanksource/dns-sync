package providers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	dbcontext "github.com/flanksource/commons-db/context"
	"github.com/flanksource/dns-sync/config"
	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"
	"sigs.k8s.io/external-dns/provider"
	"sigs.k8s.io/external-dns/provider/cloudflare"
	"sigs.k8s.io/external-dns/source/annotations"
)

var cloudflareEnv sync.Mutex

// external-dns leaves the names of its provider settings empty until this is called,
// which would make settings such as "proxied" indistinguishable.
func init() { annotations.SetAnnotationPrefix(annotations.DefaultAnnotationPrefix) }

// newCloudflareProvider resolves the token on every call, so that a sync never
// uses one that has expired since the previous sync.
func newCloudflareProvider(ctx context.Context, spec *config.CloudflareProviderConfig, domainFilter *endpoint.DomainFilter, zoneIDFilter provider.ZoneIDFilter, dryRun bool) (provider.Provider, error) {
	if spec.BaseURL != "" && spec.CustomHostnames {
		return nil, errors.New("cloudflare: custom_hostnames cannot be used with base_url, external-dns would send those requests to api.cloudflare.com")
	}

	env := map[string]string{}
	if spec.APIToken != nil {
		token, err := dbcontext.NewContext(ctx).GetEnvValueFromCache(*spec.APIToken, "")
		if err != nil {
			return nil, fmt.Errorf("cloudflare: failed to resolve api_token: %w", err)
		}
		if token == "" {
			return nil, errors.New("cloudflare: api_token is set but resolved to an empty value; check that its valueFrom source is supported")
		}
		env["CF_API_TOKEN"] = token
	}
	if spec.BaseURL != "" {
		env["CLOUDFLARE_BASE_URL"] = spec.BaseURL
	}

	// external-dns only accepts these through the environment, and reads them
	// while constructing the provider.
	cloudflareEnv.Lock()
	defer cloudflareEnv.Unlock()
	restore, err := setEnv(env)
	defer restore()
	if err != nil {
		return nil, err
	}

	p, err := cloudflare.NewCloudFlareProvider(
		domainFilter,
		zoneIDFilter,
		spec.Proxied,
		dryRun,
		cloudflare.RegionalServicesConfig{RegionKey: spec.RegionKey},
		cloudflare.CustomHostnamesConfig{
			Enabled:              spec.CustomHostnames,
			MinTLSVersion:        spec.CustomHostnamesMinTLSVersion,
			CertificateAuthority: spec.CustomHostnamesCertificateAuthority,
		},
		cloudflare.DNSRecordsConfig{PerPage: cmp.Or(spec.DNSRecordsPerPage, 100)},
	)
	if err != nil {
		return nil, err
	}
	return cloudflareProvider{p}, nil
}

// setEnv sets variables and returns a function that puts the old values back.
func setEnv(env map[string]string) (restore func(), err error) {
	var undo []func()
	restore = func() {
		for _, f := range undo {
			f()
		}
	}
	for key, value := range env {
		old, existed := os.LookupEnv(key)
		undo = append(undo, func() {
			if existed {
				_ = os.Setenv(key, old)
			} else {
				_ = os.Unsetenv(key)
			}
		})
		if err := os.Setenv(key, value); err != nil {
			return restore, err
		}
	}
	return restore, nil
}

// cloudflareProvider deletes before creating. Cloudflare rejects a CNAME while
// another record has the same name, and external-dns would go on to delete the
// old record after that failure, leaving neither.
type cloudflareProvider struct{ provider.Provider }

func (p cloudflareProvider) ApplyChanges(ctx context.Context, changes *plan.Changes) error {
	if len(changes.Delete) > 0 {
		if err := p.Provider.ApplyChanges(ctx, &plan.Changes{Delete: changes.Delete}); err != nil {
			return err
		}
	}
	return p.Provider.ApplyChanges(ctx, &plan.Changes{Create: changes.Create, UpdateOld: changes.UpdateOld, UpdateNew: changes.UpdateNew})
}
