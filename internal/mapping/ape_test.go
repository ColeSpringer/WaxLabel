package mapping

import (
	"testing"

	"github.com/colespringer/waxlabel/tag"
)

// Picard and Mp3tag name the remixer MixArtist in an APEv2 tag, so one is written so; the other
// spellings still read.
func TestAPERemixerNames(t *testing.T) {
	for _, name := range []string{"MixArtist", "MIXARTIST", " mixartist ", "REMIXER", "Remixer", "REMIXED_BY"} {
		if k, ok := CanonicalAPE(name); !ok || k != tag.Remixer {
			t.Errorf("CanonicalAPE(%q) = %q, %v; want REMIXER", name, k, ok)
		}
	}
	if got := APEName(tag.Remixer); got != "MixArtist" {
		t.Errorf("APEName(REMIXER) = %q, want MixArtist", got)
	}
}
