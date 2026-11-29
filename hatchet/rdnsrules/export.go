package rdnsrules

// RegisteredDomain is the registered domain (public suffix plus one label) of a host name, or ""
// for an address or a name with none. A thin export for build-risk-data, no behaviour of its own.
func RegisteredDomain(host string) string { return registeredDomain(host) }

// LabelsBeforeDomain returns the labels of host to the left of its registered domain (nil when
// host is the domain itself or not under it). A thin export for build-risk-data.
func LabelsBeforeDomain(host, domain string) []string { return labelsBeforeDomain(host, domain) }
