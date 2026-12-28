// Package providers creates the DNS providers that records are read from and written to.
package providers

import (
	"cmp"
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/flanksource/dns-sync/config"
	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/provider"
	awsProvider "sigs.k8s.io/external-dns/provider/aws"
)

// newRoute53Clients returns a client per configured profile, using the standard
// AWS credential chain.
func newRoute53Clients(ctx context.Context, spec *config.AWSProviderConfig) (map[string]awsProvider.Route53API, error) {
	profiles := spec.Profiles
	if len(profiles) == 0 {
		profiles = []string{""}
	}

	clients := make(map[string]awsProvider.Route53API, len(profiles))
	for _, profile := range profiles {
		cfg, err := awsconfig.LoadDefaultConfig(ctx,
			awsconfig.WithSharedConfigProfile(profile),
			// Route53 is a global service, but the SDK still requires a region.
			awsconfig.WithDefaultRegion("us-east-1"),
			awsconfig.WithRetryMaxAttempts(cmp.Or(spec.APIRetries, 3)),
		)
		if err != nil {
			return nil, fmt.Errorf("failed to load AWS config for profile %q: %w", profile, err)
		}
		if spec.AssumeRole != "" {
			cfg.Credentials = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(sts.NewFromConfig(cfg), spec.AssumeRole,
				func(o *stscreds.AssumeRoleOptions) {
					if spec.AssumeRoleExternalID != "" {
						o.ExternalID = aws.String(spec.AssumeRoleExternalID)
					}
				}))
		}
		clients[cmp.Or(profile, "default")] = route53.NewFromConfig(cfg)
	}
	return clients, nil
}

// route53Provider writes TXT values in the quoted form Route53 requires.
type route53Provider struct{ provider.Provider }

func (p route53Provider) AdjustEndpoints(endpoints []*endpoint.Endpoint) ([]*endpoint.Endpoint, error) {
	for _, ep := range endpoints {
		if ep.RecordType != endpoint.RecordTypeTXT {
			continue
		}
		for i, target := range ep.Targets {
			ep.Targets[i] = quoteTXT(UnquoteTXT(target))
		}
	}
	return p.Provider.AdjustEndpoints(endpoints)
}

// Unsupported returns why a target cannot hold a record without losing data, or
// an empty string if it can. These are gaps in the external-dns providers.
func Unsupported(spec config.ProviderConfig, ep *endpoint.Endpoint) string {
	var types []string
	switch {
	case spec.AWS != nil:
		types = []string{endpoint.RecordTypePTR}
	case spec.Cloudflare != nil:
		// cloudflare-go decodes MX records without their priority, so they would never match.
		types = []string{endpoint.RecordTypeMX, endpoint.RecordTypeSRV, endpoint.RecordTypePTR}
	case spec.Azure != nil:
		types = []string{endpoint.RecordTypeSRV, endpoint.RecordTypePTR}
		if ep.RecordType == endpoint.RecordTypeTXT && (len(ep.Targets) > 1 || len(ep.Targets) == 1 && len(ep.Targets[0]) > maxTXTChunk) {
			return "only a single TXT value of up to 255 bytes is supported"
		}
	}
	for _, t := range types {
		if ep.RecordType == t {
			return t + " records are not supported"
		}
	}
	return ""
}
