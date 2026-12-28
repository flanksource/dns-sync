# dns-sync

dns-sync makes the DNS records in one or more targets match a source. Sources and targets can be BIND zone files or DNS providers, using the providers from [external-dns](https://github.com/kubernetes-sigs/external-dns). It can run once or keep syncing on an interval.

> [!WARNING]
> In cloud targets dns-sync only changes records that it created. Zone file targets have no such protection: records that differ from the source are overwritten. Preview with `-dry-run` first.

## Install

```sh
go install github.com/flanksource/dns-sync/cmd/dns-sync@latest
```

Or use the image, `ghcr.io/flanksource/dns-sync:<version>`, with your config mounted at `/app/config.yaml`.

Or build from a checkout, which creates `bin/dns-sync`:

```sh
make build
```

## Quick start

This syncs one zone file to another, so it needs no credentials. Run it from the root of a checkout.

1. Create an empty target file. It must exist before the first sync.

   ```sh
   touch target.zone
   ```

2. Save this as `quickstart.yaml`:

   ```yaml
   zones:
     - name: example.com
       source:
         file:
           path: examples/example.com.zone
       targets:
         - file:
             path: target.zone
       record_filter:
         include_types: ["A", "AAAA", "CNAME", "MX", "TXT"]
   ```

3. Preview the changes, then apply them:

   ```sh
   dns-sync -config quickstart.yaml -once -dry-run
   dns-sync -config quickstart.yaml -once
   ```

In the log, `+` marks a record to create, `~` one to update and `-` one to delete. When a file target changes, the previous version is saved beside it as `<path>.backup.<timestamp>`.

## Syncing zone files to cloud providers

The examples share one zone file, [`examples/example.com.zone`](examples/example.com.zone). File paths are relative to the directory you run dns-sync from. The zone must already exist at the provider.

| Target | Example | Record types |
| --- | --- | --- |
| AWS Route53 | [`route53.yaml`](examples/route53.yaml) | `A`, `AAAA`, `CNAME`, `MX`, `NS`, `SRV`, `TXT` |
| Cloudflare | [`cloudflare.yaml`](examples/cloudflare.yaml) | `A`, `AAAA`, `CNAME`, `NS`, `TXT` |
| Azure DNS | [`azure.yaml`](examples/azure.yaml) | `A`, `AAAA`, `CNAME`, `MX`, `NS`, `TXT` (one value per name) |

### Ownership

Cloud targets need an `owner`, a name for this configuration such as `dns-sync`. For each record it creates, dns-sync adds a TXT record, called its mark, that names the owner:

```
www.example.com                A    192.0.2.10
_dns-sync-a.www.example.com    TXT  "heritage=external-dns,external-dns/owner=dns-sync"
```

- Records without your mark are never changed or deleted.
- If a name in the source already exists without your mark, dns-sync leaves it alone, reports a conflict and syncs the rest. It never takes over an existing record: to hand one over, delete it and let dns-sync create it.
- Keep `owner` the same. If you change it, dns-sync no longer recognises the records it created. Use a different owner for each configuration that writes to the same zone.

To also remove records that you delete from the source, set `sync.delete_orphaned: true`. A sync that would delete more than `sync.max_deletes` record sets (5 by default) changes nothing and fails.

### AWS Route53

Credentials come from the standard AWS sources: environment variables, shared config files, or an instance or pod role. To use named profiles or assume a role, set `profiles`, `assume_role` and `assume_role_external_id` under `aws`. The identity needs `route53:ListHostedZones`, `route53:ListResourceRecordSets` and `route53:ChangeResourceRecordSets`.

```yaml
zones:
  - name: example.com
    owner: dns-sync
    source:
      file:
        path: examples/example.com.zone
      domainFilter:
        filters: ["example.com"]
    targets:
      - aws:
          zone_type: public
    record_filter:
      include_types: ["A", "AAAA", "CNAME", "MX", "TXT"]
```

```sh
AWS_PROFILE=... dns-sync -config examples/route53.yaml -once -dry-run
```

Set `zone_type` if you have a public and a private zone with the same name.

### Cloudflare

Create an API token with the `Zone:Read` and `DNS:Edit` permissions, limited to the zone you are syncing.

```yaml
zones:
  - name: example.com
    owner: dns-sync
    source:
      file:
        path: examples/example.com.zone
      domainFilter:
        filters: ["example.com"]
    targets:
      - cloudflare:
          proxied: false
          dns_records_per_page: 100
    record_filter:
      include_types: ["A", "AAAA", "CNAME", "TXT"]
```

```sh
export CF_API_TOKEN=...
dns-sync -config examples/cloudflare.yaml -once -dry-run
```

`CF_API_TOKEN` can also be `file:/path/to/token`. To use a global API key instead, set `CF_API_KEY` and `CF_API_EMAIL`.

The token can also come from the config, for example from a Kubernetes secret. It is read again for every sync, so it can expire between syncs. Set `base_url` to send requests through a proxy that holds the real token:

```yaml
- cloudflare:
    base_url: https://gateway.example.com/client/v4
    api_token:
      valueFrom:
        secretKeyRef:
          name: cloudflare
          key: token
```

To avoid storing a token at all, exchange the pod's Kubernetes identity for a short-lived one (OAuth 2.0 token exchange). The token file must be under `/var/run/secrets`, and the token URL must use https:

```yaml
    api_token:
      valueFrom:
        oidc:
          identity:
            serviceAccount:
              tokenFile: /var/run/secrets/tokens/access
          exchange:
            tokenURL: https://tokens.example.com/token
            audience: dns-sync
```

If the token cannot list zones, set the zone ID in `source.recordFilter.zoneids`.

### Azure DNS

Give a service principal the `DNS Zone Contributor` role on the resource group, then save its credentials in a JSON file:

```json
{
  "tenantId": "00000000-0000-0000-0000-000000000000",
  "subscriptionId": "00000000-0000-0000-0000-000000000000",
  "resourceGroup": "dns-resources",
  "aadClientId": "00000000-0000-0000-0000-000000000000",
  "aadClientSecret": "..."
}
```

For a managed identity, replace the two `aadClient*` fields with `"useManagedIdentityExtension": true`. For workload identity, use `"useWorkloadIdentityExtension": true`.

```yaml
zones:
  - name: example.com
    owner: dns-sync
    source:
      file:
        path: examples/example.com.zone
      domainFilter:
        filters: ["example.com"]
    targets:
      - azure:
          config_file: /etc/dns-sync/azure.json
          subscription_id: 00000000-0000-0000-0000-000000000000
          resource_group: dns-resources
    record_filter:
      include_types: ["A", "AAAA", "CNAME", "MX", "TXT"]
```

```sh
dns-sync -config examples/azure.yaml -once -dry-run
```

`subscription_id` and `resource_group` override the values in the JSON file. Only public zones are supported.

### Preparing a zone file

- Start the file with `$ORIGIN example.com.` so that relative names resolve.
- End absolute names with a dot. `mail.example.com` without one becomes `mail.example.com.example.com`.
- Leave `NS` and `SOA` out of `include_types`. The provider manages its own, and syncing `NS` can replace the zone's delegation records.

## Command line

| Flag | Default | Description |
| --- | --- | --- |
| `-config file` | `config.yaml` | Path to the YAML configuration file |
| `-dry-run` | `false` | Log the planned changes without applying them |
| `-once` | `false` | Sync once and exit, instead of syncing on an interval. Exits with status 1 if any zone failed |
| `-log-level level` | `info` | Currently has no effect |
| `-version` | | Print the version and exit |

Run `dns-sync -help` for this list with examples.

## Configuration

| Setting | Default | Description |
| --- | --- | --- |
| `sync.interval` | `5m` | Time between syncs when `-once` is not set |
| `metrics_address` | `:7979` | Address that serves `/health` when `-once` is not set |
| `sync.delete_orphaned` | `false` | Delete records in the zone that are in the target but not in the source. In cloud targets, only records that dns-sync created |
| `sync.max_deletes` | `5` | Change nothing in a target if that would delete more record sets than this. `0` allows none |
| `sync.dry_run` | `false` | Log the planned changes without applying them. Same as `-dry-run` |
| `sync.record_ttl` | `300` | TTL in seconds for every record. TTLs in the source are not used |
| `zones[].name` | | Domain to sync, including subdomains. Records outside it are ignored in the source and the target |
| `zones[].owner` | | Marks the records dns-sync creates. Required for all targets except `file` and `inmemory` |
| `zones[].source` | | One provider to read from |
| `zones[].source.domainFilter.filters` | `name` | Domains to sync, if different from `name`. Also limits which provider zones are read |
| `zones[].source.recordFilter.zoneids` | all zones | Provider zone IDs to use. Not applied to Route53 |
| `zones[].targets[]` | | Providers to write to, one per list item |
| `zones[].record_filter.include_types` | `A`, `AAAA`, `CNAME`, `MX`, `NS`, `PTR`, `SRV`, `TXT` | Record types to sync |
| `zones[].record_filter.exclude_types` | none | Record types to skip |
| `zones[].record_filter.include_names` | all names | Full record names to sync, such as `www.example.com` |
| `zones[].record_filter.exclude_names` | none | Full record names to skip |

Name filters match exactly; patterns such as `*.example.com` do not work. Records excluded by a filter are ignored in both the source and the target, so they are never deleted.

The provider keys are `file`, `aws`, `azure`, `cloudflare`, `google`, `akamai`, `alibabacloud`, `coredns`, `digitalocean`, `exoscale`, `godaddy`, `inmemory`, `ns1`, `oci`, `ovh`, `pihole`, `plural`, `powerdns`, `rfc2136` and `transip`. Their settings are defined in [`config/providers.go`](config/providers.go).

## Health check

`GET /health` returns 200 while dns-sync is running on schedule, and 503 if no sync has finished for twice `sync.interval` plus 5 minutes. A failed sync does not change the status code, because a restart would not fix it. The zones that failed last time are listed in `failed_zones`.

## Known limitations

- **Unsupported records are skipped and reported as an error.** Cloudflare does not support `MX` and `SRV`, and Azure does not support `SRV` or names with more than one `TXT` value. These records are left as they are in the target. The other records still sync, but `-once` exits with status 1 unless you exclude them with `record_filter`.
- **Azure write errors do not fail the sync.** The external-dns Azure provider only logs them, so check the log for `Failed to update`.
- **Changing a name to or from a `CNAME` needs `sync.delete_orphaned: true`**, because the old record has to be deleted first. Otherwise it is reported as a conflict.
- **Delegated subdomains are part of the zone.** If `sub.example.com` is a separate zone in the same account, syncing `example.com` with `sync.delete_orphaned: true` also deletes the records there that have the same owner.
- **An empty source is an error.** dns-sync will not empty a target because its source returned no matching records.
- **These settings have no effect:** `log_level`, `log_format`, `request_timeout`, `sync.enable_notify` and `sync.notify_port`.

## Development

```sh
make build
make test
make lint
```

Every merge to `main` releases the next patch version: binaries, Linux packages and the image. To release a minor or major version, push its tag, such as `v0.1.0`.
