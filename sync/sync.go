// Package sync makes the records in DNS targets match a source.
package sync

import (
	"context"
	stderrors "errors"
	"log"
	"time"

	"github.com/flanksource/dns-sync/config"
	"github.com/flanksource/dns-sync/config/providers"
	"github.com/pkg/errors"
	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"
	"sigs.k8s.io/external-dns/provider"
)

// Synchronizer manages DNS zone synchronization
type Synchronizer struct {
	config config.Config
	health health
}

// NewSynchronizer returns a synchronizer for the zones in config.
func NewSynchronizer(config config.Config) *Synchronizer {
	for _, zone := range config.Zones {
		if len(zone.RecordFilter.IncludeTypes) == 0 {
			zone.RecordFilter.IncludeTypes = []string{"A", "AAAA", "CNAME", "MX", "NS", "PTR", "SRV", "TXT"}
		}
	}
	return &Synchronizer{
		config: config,
	}
}

// Start starts the synchronizer
func (s *Synchronizer) Start(ctx context.Context) error {
	s.health.staleAfter = 2*s.config.Sync.Interval + 5*time.Minute
	s.health.record(nil)
	if s.config.MetricsAddress != "" {
		if err := s.health.serve(ctx, s.config.MetricsAddress); err != nil {
			return err
		}
	}

	// Start periodic sync
	ticker := time.NewTicker(s.config.Sync.Interval)
	defer ticker.Stop()

	// Perform initial sync
	if _, err := s.syncAllZones(ctx); err != nil {
		log.Printf("Initial sync failed: %v", err)
	}

	// Main sync loop
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if _, err := s.syncAllZones(ctx); err != nil {
				log.Printf("Periodic sync failed: %v", err)
			}
		}
	}
}

// Once syncs all zones a single time and returns the planned changes per zone and target.
func (s *Synchronizer) Once(ctx context.Context) (map[string]map[config.TargetConfig]*plan.Changes, error) {
	return s.syncAllZones(ctx)
}

// SetZones sets the zones to synchronize
func (s *Synchronizer) SetZones(zones []*config.ZoneConfig) {
	s.config.Zones = zones
}

// syncAllZones synchronizes all configured zones
func (s *Synchronizer) syncAllZones(ctx context.Context) (map[string]map[config.TargetConfig]*plan.Changes, error) {
	changes := make(map[string]map[config.TargetConfig]*plan.Changes)
	var errs []error
	var failed []string
	for _, zoneConfig := range s.config.Zones {
		chg, err := s.syncZone(ctx, zoneConfig)
		changes[zoneConfig.Name] = chg
		if err != nil {
			log.Printf("Failed to sync zone %s: %v", zoneConfig.Name, err)
			// Continue with other zones
			errs = append(errs, errors.Wrapf(err, "zone %s", zoneConfig.Name))
			failed = append(failed, zoneConfig.Name)
		}
	}
	s.health.record(failed)
	return changes, stderrors.Join(errs...)
}

// zoneScope limits a sync to the zone's own records, so that other zones the
// credentials can reach are left alone.
func zoneScope(zone *config.ZoneConfig) *endpoint.DomainFilter {
	if zone.Source.DomainFilter.IsConfigured() {
		return endpoint.NewDomainFilter(zone.Source.DomainFilter.Filters)
	}
	return endpoint.NewDomainFilter([]string{zone.Name})
}

// syncZone synchronizes a single zone. A failing target does not stop the others.
func (s *Synchronizer) syncZone(ctx context.Context, zoneConfig *config.ZoneConfig) (map[config.TargetConfig]*plan.Changes, error) {
	log.Printf("Starting sync for zone: %s", zoneConfig.Name)

	desired, err := s.sourceRecords(ctx, zoneConfig)
	if err != nil {
		return nil, err
	}

	changes := make(map[config.TargetConfig]*plan.Changes)
	var errs []error
	for _, targetConfig := range zoneConfig.Targets {
		applied, err := s.syncTarget(ctx, zoneConfig, targetConfig, desired)
		if applied != nil {
			changes[targetConfig] = applied
		}
		if err != nil {
			errs = append(errs, errors.Wrapf(err, "target %s", targetConfig.String()))
		}
	}
	if len(errs) == 0 {
		log.Printf("Completed sync for zone: %s", zoneConfig.Name)
	}
	return changes, stderrors.Join(errs...)
}

func (s *Synchronizer) sourceRecords(ctx context.Context, zoneConfig *config.ZoneConfig) ([]*endpoint.Endpoint, error) {
	source, err := s.provider(ctx, zoneConfig, zoneConfig.Source.ProviderConfig)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get source provider for %s", zoneConfig.Source.String())
	}
	records, err := zoneRecords(ctx, source, zoneConfig, zoneConfig.Source.ProviderConfig)
	if err != nil {
		return nil, err
	}
	// The marks in a source that dns-sync also writes to describe that source only.
	_, records = splitMarks("", records)
	desired := s.filterRecords(records, zoneConfig.RecordFilter)
	if len(desired) == 0 {
		return nil, errors.Errorf("source %s has no matching records in %v, refusing to sync an empty zone",
			zoneConfig.Source.String(), zoneScope(zoneConfig).Filters)
	}

	for _, record := range desired {
		if s.config.Sync.RecordTTL > 0 {
			record.RecordTTL = endpoint.TTL(s.config.Sync.RecordTTL)
		}
		if record.RecordType == endpoint.RecordTypeTXT {
			for i, target := range record.Targets {
				record.Targets[i] = providers.UnquoteTXT(target)
			}
		}
	}
	return desired, nil
}

func (s *Synchronizer) provider(ctx context.Context, zoneConfig *config.ZoneConfig, spec config.ProviderConfig) (provider.Provider, error) {
	return providers.GetProvider(ctx, spec, endpoint.NewDomainFilter(zoneConfig.Source.DomainFilter.Filters), zoneConfig.Source.RecordFilter, s.config.Sync.DryRun)
}

func (s *Synchronizer) syncTarget(ctx context.Context, zoneConfig *config.ZoneConfig, targetConfig config.TargetConfig, source []*endpoint.Endpoint) (*plan.Changes, error) {
	target, err := s.provider(ctx, zoneConfig, targetConfig.ProviderConfig)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get provider")
	}
	existing, err := zoneRecords(ctx, target, zoneConfig, targetConfig.ProviderConfig)
	if err != nil {
		return nil, err
	}
	desired, err := target.AdjustEndpoints(copyForTarget(source, zoneConfig.Source.ProviderConfig, targetConfig.ProviderConfig))
	if err != nil {
		return nil, errors.Wrap(err, "failed to adapt records to the target")
	}
	desired, dropped, problems := dropUnsupported(targetConfig.ProviderConfig, desired)

	in := planInput{
		desired:        desired,
		existing:       existing,
		deleteOrphaned: s.config.Sync.DeleteOrphaned,
		managed: func(record *endpoint.Endpoint) bool {
			return !dropped[keyOf(record)] && providers.Unsupported(targetConfig.ProviderConfig, record) == "" &&
				len(s.filterRecords([]*endpoint.Endpoint{record}, zoneConfig.RecordFilter)) == 1
		},
	}
	if targetConfig.NeedsOwner() {
		if zoneConfig.Owner == "" {
			return nil, errors.New("owner is required for cloud targets")
		}
		in.owned, in.existing = splitMarks(zoneConfig.Owner, existing)
	}
	result := calculate(in)
	for _, conflict := range result.conflicts {
		problems = append(problems, errors.Errorf("conflict, left alone: %s", conflict))
	}

	changes := result.records
	logChanges(changes)
	log.Printf("Sync %s (%s): %d creates, %d updates, %d deletes, %d conflicts", zoneConfig.Name, targetConfig.String(),
		len(changes.Create), len(changes.UpdateNew), len(changes.Delete), len(result.conflicts))

	if limit := s.config.Sync.DeleteLimit(); len(changes.Delete) > limit {
		problems = append(problems, errors.Errorf("refusing to delete %d record sets, sync.max_deletes is %d; nothing was changed", len(changes.Delete), limit))
		return nil, stderrors.Join(problems...)
	}
	if s.config.Sync.DryRun {
		log.Printf("Dry run enabled, skipping apply changes for target %s", targetConfig.String())
		return changes, stderrors.Join(problems...)
	}
	if err := applyPlan(ctx, target, result); err != nil {
		return nil, stderrors.Join(append(problems, err)...)
	}
	return changes, stderrors.Join(problems...)
}

// applyPlan writes marks before the records they describe, and removes them after.
func applyPlan(ctx context.Context, target provider.Provider, result targetPlan) error {
	marks, err := target.AdjustEndpoints(result.addMarks)
	if err != nil {
		return errors.Wrap(err, "failed to adapt ownership marks to the target")
	}
	for _, step := range []struct {
		name    string
		changes *plan.Changes
	}{
		{"create ownership marks", &plan.Changes{Create: marks}},
		{"apply changes", result.records},
		{"remove ownership marks", &plan.Changes{Delete: result.removeMarks}},
	} {
		if len(step.changes.Create)+len(step.changes.UpdateNew)+len(step.changes.Delete) == 0 {
			continue
		}
		if err := target.ApplyChanges(ctx, step.changes); err != nil {
			return errors.Wrapf(err, "failed to %s", step.name)
		}
	}
	return nil
}

func logChanges(changes *plan.Changes) {
	for _, i := range changes.Create {
		log.Printf("+%s\n", i.String())
	}
	for n, i := range changes.UpdateNew {
		log.Printf("~%s => %s\n", changes.UpdateOld[n].String(), i.String())
	}
	for _, i := range changes.Delete {
		log.Printf("-%s\n", i.String())
	}
}

// copyForTarget copies the records, because targets adjust them in place.
// Provider-specific settings only carry over between providers of the same kind.
func copyForTarget(records []*endpoint.Endpoint, source, target config.ProviderConfig) []*endpoint.Endpoint {
	sameKind := source.AWS != nil && target.AWS != nil || source.Cloudflare != nil && target.Cloudflare != nil
	copies := make([]*endpoint.Endpoint, len(records))
	for i, record := range records {
		copies[i] = record.DeepCopy()
		if !sameKind {
			copies[i].ProviderSpecific = nil
		}
	}
	return copies
}

// dropUnsupported removes record sets the target cannot hold, and returns their
// keys so that they are left untouched in the target.
func dropUnsupported(spec config.ProviderConfig, desired []*endpoint.Endpoint) (kept []*endpoint.Endpoint, dropped map[recordKey]bool, errs []error) {
	dropped = map[recordKey]bool{}
	for _, record := range desired {
		if reason := providers.Unsupported(spec, record); reason != "" {
			dropped[keyOf(record)] = true
			errs = append(errs, errors.Errorf("skipped %s %s: %s; exclude it with record_filter", record.DNSName, record.RecordType, reason))
			continue
		}
		kept = append(kept, record)
	}
	return kept, dropped, errs
}

// zoneRecords returns all of the zone's records, one endpoint per record set.
func zoneRecords(ctx context.Context, p provider.Provider, zone *config.ZoneConfig, spec config.ProviderConfig) ([]*endpoint.Endpoint, error) {
	records, err := p.Records(ctx)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to fetch records from %s for zone %s", spec.String(), zone.Name)
	}

	scope := zoneScope(zone)
	var inZone []*endpoint.Endpoint
	for _, record := range records {
		if scope.Match(record.DNSName) {
			inZone = append(inZone, record)
		}
	}
	log.Printf("Fetched %d records, %d in zone %s, from %s", len(records), len(inZone), zone.Name, spec.String())
	return mergeRecords(inZone), nil
}

// filterRecords filters records based on the configured filter
func (s *Synchronizer) filterRecords(records []*endpoint.Endpoint, filter config.RecordFilterConfig) []*endpoint.Endpoint {
	var filtered []*endpoint.Endpoint

	for _, record := range records {
		// Check if record type should be included
		if len(filter.IncludeTypes) > 0 {
			included := false
			for _, includeType := range filter.IncludeTypes {
				if record.RecordType == includeType {
					included = true
					break
				}
			}
			if !included {
				continue
			}
		}

		// Check if record type should be excluded
		excluded := false
		for _, excludeType := range filter.ExcludeTypes {
			if record.RecordType == excludeType {
				excluded = true
				break
			}
		}
		if excluded {
			continue
		}

		// Check if record name should be included
		if len(filter.IncludeNames) > 0 {
			included := false
			for _, includeName := range filter.IncludeNames {
				if matchesPattern(record.DNSName, includeName) {
					included = true
					break
				}
			}
			if !included {
				continue
			}
		}

		// Check if record name should be excluded
		excluded = false
		for _, excludeName := range filter.ExcludeNames {
			if matchesPattern(record.DNSName, excludeName) {
				excluded = true
				break
			}
		}
		if excluded {
			continue
		}

		filtered = append(filtered, record)
	}

	return filtered
}

// matchesPattern checks if a name matches a pattern (supports basic wildcards)
func matchesPattern(name, pattern string) bool {
	// Simple pattern matching - could be enhanced with regex or glob patterns
	if pattern == "*" {
		return true
	}

	// For now, just do exact matching
	return name == pattern
}

// ZoneStatus represents the sync status of a zone
type ZoneStatus struct {
	Name         string         `json:"name"`
	LastSync     time.Time      `json:"last_sync"`
	LastError    string         `json:"last_error,omitempty"`
	RecordCount  int            `json:"record_count"`
	TargetStatus []TargetStatus `json:"target_status"`
}

// TargetStatus represents the sync status for a specific target
type TargetStatus struct {
	Provider    string    `json:"provider"`
	ZoneID      string    `json:"zone_id"`
	LastSync    time.Time `json:"last_sync"`
	LastError   string    `json:"last_error,omitempty"`
	RecordCount int       `json:"record_count"`
}

// GetStatus returns the current sync status
func (s *Synchronizer) GetStatus() []ZoneStatus {
	// This would be implemented to track and return sync status
	// For now, return empty slice
	return []ZoneStatus{}
}
