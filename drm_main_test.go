package drm_test

import (
	"fmt"
	"os"
	"testing"

	"github.com/NeowayLabs/drm"
)

type (
	cardDetail struct {
		version      drm.Version
		capabilities map[uint64]uint64
	}
)

var (
	card, errCard = drm.Available()
	cards         = map[string]cardDetail{
		"i915": cardDetail{
			version: drm.Version{
				Major: 1,
				Minor: 6,
				Patch: 1,
				Name:  "i915",
				Desc:  "i915",
				Date:  "20160425",
			},
			capabilities: map[uint64]uint64{
				drm.CapDumbBuffer:         1,
				drm.CapVBlankHighCRTC:     1,
				drm.CapDumbPreferredDepth: 24,
				drm.CapDumbPreferShadow:   1,
				drm.CapPrime:              3,
				drm.CapTimestampMonotonic: 1,
				drm.CapAsyncPageFlip:      0,
				drm.CapCursorWidth:        256,
				drm.CapCursorHeight:       256,

				drm.CapAddFB2Modifiers: 1,
			},
		},
	}
	cardInfo cardDetail
)

func TestMain(m *testing.M) {
	cards[""] = cards["i915"] // i915 bug in 4.8 kernel?

	if errCard != nil {
		// No DRM device in this environment. The hardware-backed tests below
		// cannot run, so skip them rather than aborting the whole binary -
		// logic-only tests (enumeration parsing, fd lifecycle against a fake
		// device) still execute.
		fmt.Fprintln(os.Stderr, "No graphics card available, skipping hardware tests")
		os.Exit(m.Run())
	}
	if _, ok := cards[card.Name]; !ok {
		fmt.Fprintf(os.Stderr, "No tests for card %s, skipping hardware tests\n", card.Name)
		os.Exit(m.Run())
	}
	cardInfo = cards[card.Name]
	os.Exit(m.Run())
}
