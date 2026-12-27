package statusview

import nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"

// SecondConfig is the config that a delivery to a node's running image, or a rollback of its config,
// replaces besides the running image's. It is the staged image's config or the pending one.
type SecondConfig struct {
	// Version is the config's version, or empty if the node has no such config. Pending is set if it
	// is the pending config.
	Version string
	Pending bool
	// Unread says why the node cannot read what the choice depends on. The rest is then unset.
	Unread string
}

// SecondConfigOf returns the second config of a node with the status st, as chalkd chooses it.
// chalkd leaves the known-good image alone. It does not count a staged image either while no image
// but the running one has a config slot, and the staged config version is empty then.
func SecondConfigOf(st *nodev1.StatusResponse) SecondConfig {
	knownGood, staged := st.GetBoot().GetStagedKnownGood(), st.GetStagedConfigVersion()
	unread := st.GetBoot().GetError()
	for _, e := range st.GetErrors() {
		if e.GetSection() == "staged config" && !knownGood || e.GetSection() == "pending config" && (knownGood || staged == "") {
			unread = e.GetMessage()
		}
	}
	switch {
	case unread != "":
		return SecondConfig{Unread: unread}
	case staged != "" && !knownGood:
		return SecondConfig{Version: staged}
	}
	return SecondConfig{Version: st.GetPendingConfig().GetVersion(), Pending: st.GetPendingConfig() != nil}
}
