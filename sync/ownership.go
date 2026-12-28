package sync

import (
	"strings"

	"github.com/flanksource/dns-sync/config/providers"
	"sigs.k8s.io/external-dns/endpoint"
)

// Ownership is recorded in a TXT record beside each record set, called its mark:
//
//	www.example.com A  ->  _dns-sync-a.www.example.com TXT "heritage=external-dns,external-dns/owner=<owner>"
//
// The value is in external-dns's format, so other external-dns instances leave
// our records alone. external-dns's own TXT registry is not used because it
// cannot recognise its marks for TXT and SRV records, puts the mark of the apex
// outside the zone, and does not create the mark before the record.
const (
	markPrefix   = "_dns-sync-"
	markWildcard = "_wildcard"
	markTTL      = 300
)

// ownership holds the marks found in a target. A nil ownership means that the
// target is not shared, and that every record in it is ours.
type ownership struct {
	owner string
	marks map[recordKey]*endpoint.Endpoint
}

// splitMarks separates marks from the other records. A TXT record that has the
// name of a mark but not its content is returned as an ordinary record.
func splitMarks(owner string, records []*endpoint.Endpoint) (*ownership, []*endpoint.Endpoint) {
	o := &ownership{owner: owner, marks: map[recordKey]*endpoint.Endpoint{}}
	var others []*endpoint.Endpoint
	for _, record := range records {
		if marked, ok := markedKey(record); ok {
			o.marks[marked] = record
			continue
		}
		others = append(others, record)
	}
	return o, others
}

func markName(key recordKey) string {
	name := key.name
	if rest, ok := strings.CutPrefix(name, "*."); ok {
		name = markWildcard + "." + rest
	}
	return markPrefix + strings.ToLower(key.recordType) + "." + name
}

func markedKey(record *endpoint.Endpoint) (recordKey, bool) {
	rest, ok := strings.CutPrefix(keyOf(record).name, markPrefix)
	if !ok || record.RecordType != endpoint.RecordTypeTXT || markOwner(record) == "" {
		return recordKey{}, false
	}
	recordType, name, ok := strings.Cut(rest, ".")
	if !ok {
		return recordKey{}, false
	}
	if parent, ok := strings.CutPrefix(name, markWildcard+"."); ok {
		name = "*." + parent
	}
	return recordKey{name: name, recordType: strings.ToUpper(recordType), setIdentifier: record.SetIdentifier}, true
}

// markOwner returns the owner named by a mark, or an empty string if the record
// is not a mark or has more than one value.
func markOwner(record *endpoint.Endpoint) string {
	if len(record.Targets) != 1 {
		return ""
	}
	labels, err := endpoint.NewLabelsFromStringPlain(providers.UnquoteTXT(record.Targets[0]))
	if err != nil {
		return ""
	}
	return labels[endpoint.OwnerLabelKey]
}

func (o *ownership) owns(key recordKey) bool {
	if o == nil {
		return true
	}
	mark, ok := o.marks[key]
	return ok && markOwner(mark) == o.owner
}

func (o *ownership) newMark(record *endpoint.Endpoint) *endpoint.Endpoint {
	labels := endpoint.Labels{endpoint.OwnerLabelKey: o.owner}
	return endpoint.NewEndpointWithTTL(markName(keyOf(record)), endpoint.RecordTypeTXT, markTTL, labels.SerializePlain(false)).
		WithSetIdentifier(record.SetIdentifier)
}
