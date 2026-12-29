package identity

import (
	"slices"
	"strings"

	"github.com/google/uuid"
)

// PersonalSpaceLabel is what a personal space (the personal organization and
// the one personal team inside it) is called. Its owner reads the label alone;
// everybody else reads it with whose space it is (PersonalSpaceName).
const PersonalSpaceLabel = "Personal space"

const (
	personalSpaceNamePrefix = PersonalSpaceLabel + " · "
	// legacyPersonalSpaceSuffix ends the name a personal space was given
	// before it had a label of its own: "<account name>'s team".
	legacyPersonalSpaceSuffix = "'s team"
)

// PersonalSpaceName names u's personal space on a surface that is not u's
// own: the label, then the account's display name. An account with none gets
// the label alone. It never carries the address: the name is read by people
// who may not read the owner's, a config curator of one of its teams among
// them.
func PersonalSpaceName(u User) string {
	if name := strings.TrimSpace(u.Name); name != "" {
		return personalSpaceNamePrefix + name
	}
	return PersonalSpaceLabel
}

// PersonalSpaceNameGiven reports whether stored is a name a personal space was
// given rather than one somebody chose. The two worded forms are recognised by
// their wording, not by the owner's present name: an account that changed name
// did not choose the one its space was given before. The bare address, given
// to an account with no name, is recognised among the addresses owner holds or
// held.
func PersonalSpaceNameGiven(stored string, owner User) bool {
	if stored == PersonalSpaceLabel || strings.HasPrefix(stored, personalSpaceNamePrefix) ||
		strings.HasSuffix(stored, legacyPersonalSpaceSuffix) {
		return true
	}
	return stored != "" && (stored == owner.Email || slices.Contains(owner.EmailHistory, stored))
}

// PersonalSpaceTitle is what viewerID reads for a personal space stored under
// the name stored and owned by owner. A chosen name is shown as it is.
func PersonalSpaceTitle(stored string, owner User, viewerID string) string {
	switch {
	case !PersonalSpaceNameGiven(stored, owner):
		return stored
	case viewerID != "" && viewerID == owner.ID:
		return PersonalSpaceLabel
	default:
		return PersonalSpaceName(owner)
	}
}

const personalSpaceSlugPrefix = "personal-"

// PersonalSpaceSlugDrawn reports whether slug is one a personal space draws,
// rather than an older one derived from its owner's address.
func PersonalSpaceSlugDrawn(slug string) bool {
	return strings.HasPrefix(slug, personalSpaceSlugPrefix)
}

// NewPersonalSpaceSlug draws a slug for a personal space. It carries nothing
// of the account: a slug sits in links, lists and logs that other people read.
func NewPersonalSpaceSlug() string {
	id := uuid.New()
	return personalSpaceSlugPrefix + strings.ReplaceAll(id.String(), "-", "")[:12]
}
