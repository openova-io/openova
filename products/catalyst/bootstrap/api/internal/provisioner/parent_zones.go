package provisioner

import "strings"

// RecordedParentZones returns the parent zones in which the records of the
// Sovereign of req were written: the named ones, or the zone above its FQDN.
func RecordedParentZones(req *Request) []string {
	zones := make([]string, 0, len(req.ParentDomains))
	for _, pd := range req.ParentDomains {
		if pd.Name != "" {
			zones = append(zones, pd.Name)
		}
	}
	if idx := strings.IndexByte(req.SovereignFQDN, '.'); len(zones) == 0 && idx > 0 {
		zones = append(zones, req.SovereignFQDN[idx+1:])
	}
	return zones
}
