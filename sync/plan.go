package sync

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/flanksource/dns-sync/config/providers"
	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"
)

// recordKey identifies a record set: all values with the same name and type.
type recordKey struct {
	name          string
	recordType    string
	setIdentifier string
}

func (k recordKey) String() string { return k.name + " " + k.recordType }

func keyOf(e *endpoint.Endpoint) recordKey {
	return recordKey{
		name:          strings.TrimSuffix(strings.TrimSpace(strings.ToLower(e.DNSName)), "."),
		recordType:    e.RecordType,
		setIdentifier: e.SetIdentifier,
	}
}

// mergeRecords combines records with the same key into one endpoint per record
// set. Some providers return an endpoint per value, but cloud providers write a
// whole set at once, so separate endpoints would overwrite each other.
func mergeRecords(records []*endpoint.Endpoint) []*endpoint.Endpoint {
	sets := map[recordKey]*endpoint.Endpoint{}
	var merged []*endpoint.Endpoint
	for _, record := range records {
		set, ok := sets[keyOf(record)]
		if !ok {
			set = record.DeepCopy()
			set.Targets = nil
			sets[keyOf(record)] = set
			merged = append(merged, set)
		}
		for _, target := range record.Targets {
			if findTarget(set, target) == -1 {
				set.Targets = append(set.Targets, target)
			}
		}
	}
	return merged
}

// planInput describes a target. All record lists have one endpoint per record set.
type planInput struct {
	// desired are the records the target should have.
	desired []*endpoint.Endpoint
	// existing are all records in the target, except for marks. Those that are not
	// managed are only used to find conflicts.
	existing []*endpoint.Endpoint
	// managed reports whether the record filter lets us change an existing record.
	managed func(*endpoint.Endpoint) bool
	// owned is nil for targets that are not shared with others.
	owned *ownership
	// deleteOrphaned deletes our records that are missing from desired.
	deleteOrphaned bool
}

// targetPlan is applied in the order of its fields. A mark exists for as long as
// its record does, so that a failure part-way never leaves a record of ours that
// we do not recognise as our own.
type targetPlan struct {
	addMarks    []*endpoint.Endpoint
	records     *plan.Changes
	removeMarks []*endpoint.Endpoint
	conflicts   []string
}

// calculate returns the changes that make a target match desired without touching
// records that are not ours.
func calculate(in planInput) targetPlan {
	existing := map[recordKey]*endpoint.Endpoint{}
	byName := map[string][]*endpoint.Endpoint{}
	for _, e := range in.existing {
		existing[keyOf(e)] = e
		byName[keyOf(e).name] = append(byName[keyOf(e).name], e)
	}
	wanted := map[recordKey]bool{}
	for _, d := range in.desired {
		wanted[keyOf(d)] = true
	}

	result := targetPlan{records: &plan.Changes{}}
	deleted := map[recordKey]bool{}
	if in.deleteOrphaned {
		for _, e := range in.existing {
			if key := keyOf(e); !wanted[key] && in.managed(e) && in.owned.owns(key) {
				deleted[key] = true
				result.records.Delete = append(result.records.Delete, e)
			}
		}
	}

	for _, d := range in.desired {
		key := keyOf(d)
		current, exists := existing[key]
		if reason := in.conflict(d, current, byName[key.name], deleted); reason != "" {
			result.conflicts = append(result.conflicts, fmt.Sprintf("%s: %s", key, reason))
			continue
		}
		switch {
		case !exists:
			if in.owned != nil && !in.owned.owns(key) {
				if mark := in.owned.newMark(d); existing[keyOf(mark)] != nil {
					result.conflicts = append(result.conflicts, fmt.Sprintf("%s: the name of its ownership mark, %s, is in use", key, mark.DNSName))
					continue
				}
				result.addMarks = append(result.addMarks, in.owned.newMark(d))
			}
			result.records.Create = append(result.records.Create, d)
		case needsUpdate(d, current):
			result.records.UpdateOld = append(result.records.UpdateOld, current)
			result.records.UpdateNew = append(result.records.UpdateNew, withCurrentSpelling(d, current))
		}
	}

	if in.owned != nil {
		for key, mark := range in.owned.marks {
			gone := deleted[key] || existing[key] == nil && !wanted[key]
			if gone && in.owned.owns(key) {
				result.removeMarks = append(result.removeMarks, mark)
			}
		}
		slices.SortFunc(result.removeMarks, func(a, b *endpoint.Endpoint) int { return strings.Compare(a.DNSName, b.DNSName) })
	}
	return result
}

// conflict returns why a desired record cannot be written, or an empty string.
func (in planInput) conflict(desired, current *endpoint.Endpoint, sameName []*endpoint.Endpoint, deleted map[recordKey]bool) string {
	key := keyOf(desired)
	if !in.owned.owns(key) {
		if current != nil {
			return "already exists and is not owned by " + in.owned.owner
		}
		if mark := in.owned.marks[key]; mark != nil {
			return "is reserved by owner " + markOwner(mark)
		}
	}
	for _, other := range sameName {
		if other == current || deleted[keyOf(other)] {
			continue
		}
		if isAddress(desired) && isAddress(other) && (key.recordType == endpoint.RecordTypeCNAME) != (other.RecordType == endpoint.RecordTypeCNAME) {
			return fmt.Sprintf("a CNAME cannot share a name with the existing %s record", other.RecordType)
		}
	}
	return ""
}

// isAddress reports whether a record says where a name points to. Whether a CNAME
// may share its name with other types, such as MX, depends on the provider.
func isAddress(e *endpoint.Endpoint) bool {
	return e.RecordType == endpoint.RecordTypeA || e.RecordType == endpoint.RecordTypeAAAA || e.RecordType == endpoint.RecordTypeCNAME
}

func needsUpdate(desired, current *endpoint.Endpoint) bool {
	if len(desired.Targets) != len(current.Targets) {
		return true
	}
	for _, target := range desired.Targets {
		if findTarget(current, target) == -1 {
			return true
		}
	}
	if desired.RecordTTL.IsConfigured() && desired.RecordTTL != current.RecordTTL {
		return true
	}
	return hasPropertyNotIn(desired, current) || hasPropertyNotIn(current, desired)
}

func hasPropertyNotIn(a, b *endpoint.Endpoint) bool {
	for _, property := range a.ProviderSpecific {
		if value, _ := b.GetProviderSpecificProperty(property.Name); value != property.Value {
			return true
		}
	}
	return false
}

// withCurrentSpelling returns desired with unchanged targets written as the
// provider returned them. Providers match values by exact text, and would
// otherwise replace a value that only differs in case or quoting.
func withCurrentSpelling(desired, current *endpoint.Endpoint) *endpoint.Endpoint {
	updated := desired.DeepCopy()
	for i, target := range updated.Targets {
		if j := findTarget(current, target); j != -1 {
			updated.Targets[i] = current.Targets[j]
		}
	}
	return updated
}

func findTarget(e *endpoint.Endpoint, target string) int {
	want := canonicalTarget(e.RecordType, target)
	return slices.IndexFunc(e.Targets, func(t string) bool {
		return canonicalTarget(e.RecordType, t) == want
	})
}

// canonicalTarget returns a form of target that is equal for equivalent values.
func canonicalTarget(recordType, target string) string {
	if recordType == endpoint.RecordTypeTXT {
		return providers.UnquoteTXT(target)
	}
	if addr, err := netip.ParseAddr(target); err == nil {
		return addr.String()
	}
	return strings.TrimSuffix(strings.ToLower(strings.Join(strings.Fields(target), " ")), ".")
}
