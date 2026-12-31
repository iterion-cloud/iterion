package identity

import (
	"cmp"
	"slices"
)

// SessionLinksRemoved is which of an account's links
// Store.DeleteSessionOIDCLinks deletes: those a signed-in session wrote,
// every one or lineageID's alone, less the oldest when the account holds no
// password and would keep none.
func SessionLinksRemoved(links []OIDCLink, lineageID string, password bool) []OIDCLink {
	var removed []OIDCLink
	for _, l := range links {
		if l.SessionLineage != "" && (lineageID == "" || l.SessionLineage == lineageID) {
			removed = append(removed, l)
		}
	}
	if password || len(removed) < len(links) || len(removed) == 0 {
		return removed
	}
	slices.SortFunc(removed, func(a, b OIDCLink) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.ProviderUserID, b.ProviderUserID))
	})
	return removed[1:]
}
