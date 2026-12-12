package hostsfile

import "fmt"

// hostCounts counts how many entries use each host string. It backs the
// name-versus-host collision rule shared by ValidateNames and NetBox name
// generation, so both apply the same per-entry check. It does not cover the
// duplicate-name check or hosts merged in later (e.g. from the CLI).
type hostCounts map[string]int

// matchesOtherHost reports whether name equals the host of any entry other
// than the one owning ownHost. A name equal to its own host is allowed, so
// exactly one occurrence of ownHost is discounted.
func (c hostCounts) matchesOtherHost(name, ownHost string) bool {
	n := c[name]
	if name == ownHost {
		n--
	}
	return n > 0
}

// ValidateNames rejects display names that would make two targets
// indistinguishable: a name used twice, or a name equal to another entry's
// host. A name is the target's identity in the UI, so either collision would
// make two rows visually ambiguous.
func ValidateNames(doc Document) error {
	all := append([]Entry(nil), doc.Hosts...)
	for _, g := range doc.Groups {
		all = append(all, g.Hosts...)
	}
	counts := make(hostCounts, len(all))
	for _, h := range all {
		counts[h.Host]++
	}
	seen := make(map[string]bool)
	for _, h := range all {
		if h.Name == "" {
			continue
		}
		if seen[h.Name] {
			return fmt.Errorf("duplicate name %q: names must be unique", h.Name)
		}
		seen[h.Name] = true
		if counts.matchesOtherHost(h.Name, h.Host) {
			return fmt.Errorf("name %q is also used as a host by another entry", h.Name)
		}
	}
	return nil
}
