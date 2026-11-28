package gputypes

import (
	"sync"
	"testing"
)

// allCapabilityFeatures is every feature the capability query consults: the
// three compression families, the Depth32FloatStencil8 format feature, the two
// usage-gating features and Float32Filterable for SampleType.
var allCapabilityFeatures = Features(
	FeatureTextureCompressionBC | FeatureTextureCompressionETC2 | FeatureTextureCompressionASTC |
		FeatureDepth32FloatStencil8 | FeatureBGRA8UnormStorage |
		FeatureRG11B10UfloatRenderable | FeatureFloat32Filterable)

// allNamedFormats enumerates the contiguous named TextureFormat values 1..N,
// the same walk TestTextureFormatTableComplete uses to prove the enum is dense.
func allNamedFormats() []TextureFormat {
	var out []TextureFormat
	for f := TextureFormat(1); f.String() != nameUnknown; f++ {
		out = append(out, f)
	}
	return out
}

// TestCapabilityMatchesFormatHelpers is the core parity guarantee: every fact
// embedded in a Capability result is exactly what the pre-existing per-aspect
// helpers return, so the unified entry never disagrees with the methods it
// replaces. It runs for every named format, every aspect and both an empty and
// a fully featured adapter, independently of whether the query is available.
func TestCapabilityMatchesFormatHelpers(t *testing.T) {
	featureSets := []Features{0, allCapabilityFeatures}
	aspects := []TextureAspect{
		TextureAspectAll,
		TextureAspectUndefined,
		TextureAspectDepthOnly,
		TextureAspectStencilOnly,
	}
	for _, f := range allNamedFormats() {
		for _, aspect := range aspects {
			for _, feats := range featureSets {
				got := f.Capability(TextureFormatUndefined, aspect, TextureUsageCopyDst, feats)

				if w, h := f.BlockDimensions(); got.BlockWidth != w || got.BlockHeight != h {
					t.Errorf("%v.Capability: block %dx%d, helper %dx%d", f, got.BlockWidth, got.BlockHeight, w, h)
				}
				wantSize, wantSizeOK := f.BlockCopySizeAspect(aspect)
				if got.BlockCopySize != wantSize || got.BlockCopySizeOK != wantSizeOK {
					t.Errorf("%v.Capability(%v): block copy size (%d,%v), helper (%d,%v)",
						f, aspect, got.BlockCopySize, got.BlockCopySizeOK, wantSize, wantSizeOK)
				}
				wantSample, wantSampleOK := f.SampleType(aspect, feats)
				if got.SampleType != wantSample || got.SampleTypeOK != wantSampleOK {
					t.Errorf("%v.Capability(%v): sample type (%v,%v), helper (%v,%v)",
						f, aspect, got.SampleType, got.SampleTypeOK, wantSample, wantSampleOK)
				}
				if got.Components != f.ComponentsWithAspect(aspect) {
					t.Errorf("%v.Capability(%v): components %d, helper %d",
						f, aspect, got.Components, f.ComponentsWithAspect(aspect))
				}
			}
		}
	}
}

// TestCapabilityUnknownFormat covers the first failure class and its zero
// values: an unknown format is reported before any other check and carries no
// allowed usage, required feature or block facts.
func TestCapabilityUnknownFormat(t *testing.T) {
	for _, f := range []TextureFormat{TextureFormatUndefined, TextureFormat(0xFFFF), TextureFormat(0x10000)} {
		// Even with an otherwise valid view, aspect and usage the format is the
		// first thing checked, so the reason is always UnknownFormat.
		got := f.Capability(TextureFormatUndefined, TextureAspectAll, TextureUsageCopyDst, allCapabilityFeatures)
		if got.Available || got.Reason != FormatUnavailableUnknownFormat {
			t.Errorf("%v.Capability = (available=%v, reason=%v), want (false, UnknownFormat)",
				f, got.Available, got.Reason)
		}
		if got.AllowedUsages != 0 || got.RequiredFeature != 0 ||
			got.BlockWidth != 0 || got.BlockHeight != 0 || got.Components != 0 ||
			got.BlockCopySize != 0 || got.BlockCopySizeOK || got.SampleTypeOK {
			t.Errorf("%v: unknown-format result must carry zero facts, got %+v", f, got)
		}
	}
}

// TestCapabilityViewCompatibility checks that a view is accepted only when it
// is the texture format, the default (Undefined) or the same format with only
// the sRGB suffix changed.
func TestCapabilityViewCompatibility(t *testing.T) {
	compatible := []struct {
		texture TextureFormat
		view    TextureFormat
	}{
		{TextureFormatRGBA8Unorm, TextureFormatUndefined},
		{TextureFormatRGBA8Unorm, TextureFormatRGBA8Unorm},
		{TextureFormatRGBA8Unorm, TextureFormatRGBA8UnormSrgb},
		{TextureFormatRGBA8UnormSrgb, TextureFormatRGBA8Unorm},
		{TextureFormatBC7RGBAUnorm, TextureFormatBC7RGBAUnormSrgb},
		{TextureFormatBC7RGBAUnormSrgb, TextureFormatBC7RGBAUnorm},
		{TextureFormatASTC4x4Unorm, TextureFormatASTC4x4UnormSrgb},
		{TextureFormatASTC12x12UnormSrgb, TextureFormatASTC12x12Unorm},
		{TextureFormatETC2RGB8UnormSrgb, TextureFormatETC2RGB8Unorm},
		// Non-sRGB formats are their own compatible view.
		{TextureFormatR8Unorm, TextureFormatR8Unorm},
	}
	for _, c := range compatible {
		got := c.texture.Capability(c.view, TextureAspectAll, TextureUsageCopyDst, allCapabilityFeatures)
		if got.Reason == FormatUnavailableIncompatibleView {
			t.Errorf("view %v of texture %v rejected as incompatible", c.view, c.texture)
		}
	}

	incompatible := []struct {
		texture TextureFormat
		view    TextureFormat
	}{
		{TextureFormatRGBA8Unorm, TextureFormatR8Unorm},
		{TextureFormatRGBA8Unorm, TextureFormatBGRA8Unorm},
		{TextureFormatR8Unorm, TextureFormatRG8Unorm},
		{TextureFormatBC7RGBAUnorm, TextureFormatBC1RGBAUnorm},
		// sRGB twins of a different family are still a different format.
		{TextureFormatRGBA8Unorm, TextureFormatBGRA8UnormSrgb},
		// An out-of-enum view format can never match.
		{TextureFormatRGBA8Unorm, TextureFormat(0xFFFF)},
	}
	for _, c := range incompatible {
		got := c.texture.Capability(c.view, TextureAspectAll, TextureUsageCopyDst, allCapabilityFeatures)
		if got.Available || got.Reason != FormatUnavailableIncompatibleView {
			t.Errorf("view %v of texture %v: got (available=%v, reason=%v), want IncompatibleView",
				c.view, c.texture, got.Available, got.Reason)
		}
	}
}

// TestCapabilityCombinedDepthStencilAspect checks that the combined formats
// refuse an all-aspects view with an explicit reason, and answer per-aspect
// block size and sample type (never an implicit zero) for a single aspect.
func TestCapabilityCombinedDepthStencilAspect(t *testing.T) {
	combined := []TextureFormat{TextureFormatDepth24PlusStencil8, TextureFormatDepth32FloatStencil8}

	// All and Undefined both mean "every aspect": unavailable, with the block
	// size and sample type flags reporting undefined rather than zero-as-valid.
	for _, f := range combined {
		feats := allCapabilityFeatures // D32S8 needs its feature; supplying it isolates the aspect check.
		for _, aspect := range []TextureAspect{TextureAspectAll, TextureAspectUndefined} {
			got := f.Capability(TextureFormatUndefined, aspect, TextureUsageCopyDst, feats)
			if got.Available || got.Reason != FormatUnavailableIncompatibleAspect {
				t.Errorf("%v aspect %v: got (available=%v, reason=%v), want IncompatibleAspect",
					f, aspect, got.Available, got.Reason)
			}
			if got.BlockCopySizeOK || got.SampleTypeOK {
				t.Errorf("%v aspect %v: all-aspects block size/sample type must be flagged undefined", f, aspect)
			}
		}
	}

	// Single aspects are available (with the format feature) and carry the
	// per-aspect facts the helpers define.
	single := []struct {
		f          TextureFormat
		aspect     TextureAspect
		copySize   uint32
		copyOK     bool
		sample     TextureSampleType
		components uint8
	}{
		{TextureFormatDepth24PlusStencil8, TextureAspectStencilOnly, 1, true, TextureSampleTypeUint, 1},
		{TextureFormatDepth24PlusStencil8, TextureAspectDepthOnly, 0, false, TextureSampleTypeDepth, 1},
		{TextureFormatDepth32FloatStencil8, TextureAspectStencilOnly, 1, true, TextureSampleTypeUint, 1},
		{TextureFormatDepth32FloatStencil8, TextureAspectDepthOnly, 4, true, TextureSampleTypeDepth, 1},
	}
	for _, c := range single {
		got := c.f.Capability(TextureFormatUndefined, c.aspect, TextureUsageCopyDst, allCapabilityFeatures)
		if !got.Available || got.Reason != FormatUnavailableNone {
			t.Fatalf("%v aspect %v: got reason %v, want available", c.f, c.aspect, got.Reason)
		}
		if got.BlockCopySize != c.copySize || got.BlockCopySizeOK != c.copyOK ||
			got.SampleType != c.sample || !got.SampleTypeOK || got.Components != c.components {
			t.Errorf("%v aspect %v facts = (size %d/%v, sample %v, comps %d), want (size %d/%v, sample %v, comps %d)",
				c.f, c.aspect, got.BlockCopySize, got.BlockCopySizeOK, got.SampleType, got.Components,
				c.copySize, c.copyOK, c.sample, c.components)
		}
	}

	// Single-aspect depth/stencil formats are not combined and accept All.
	for _, f := range []TextureFormat{TextureFormatDepth16Unorm, TextureFormatDepth32Float, TextureFormatStencil8} {
		got := f.Capability(TextureFormatUndefined, TextureAspectAll, TextureUsageCopyDst, allCapabilityFeatures)
		if got.Reason == FormatUnavailableIncompatibleAspect {
			t.Errorf("%v is single-aspect and must not require an explicit aspect", f)
		}
	}
}

// TestCapabilityCompressionFeature checks the adapter-capability class:
// compressed formats are unavailable without their family feature and
// available with it, while non-compressed formats are unaffected by which
// compression features the adapter has.
func TestCapabilityCompressionFeature(t *testing.T) {
	cases := []struct {
		format  TextureFormat
		feature Feature
	}{
		{TextureFormatBC7RGBAUnorm, FeatureTextureCompressionBC},
		{TextureFormatBC1RGBAUnormSrgb, FeatureTextureCompressionBC},
		{TextureFormatETC2RGB8Unorm, FeatureTextureCompressionETC2},
		{TextureFormatEACRG11Snorm, FeatureTextureCompressionETC2},
		{TextureFormatASTC4x4Unorm, FeatureTextureCompressionASTC},
		{TextureFormatASTC12x12UnormSrgb, FeatureTextureCompressionASTC},
	}
	for _, c := range cases {
		required := c.format.requiredFeature()
		if required != c.feature {
			t.Errorf("%v.requiredFeature() = %v, want %v", c.format, required, c.feature)
		}

		// No features, and every compression feature except the required one,
		// both leave it unavailable. (The wrong family's feature must not count.)
		allCompression := Features(FeatureTextureCompressionBC | FeatureTextureCompressionETC2 | FeatureTextureCompressionASTC)
		wrongFamily := allCompression &^ Features(c.feature)
		for _, feats := range []Features{0, wrongFamily} {
			got := c.format.Capability(TextureFormatUndefined, TextureAspectAll, TextureUsageCopyDst, feats)
			if got.Available || got.Reason != FormatUnavailableMissingFeature || got.RequiredFeature != c.feature {
				t.Errorf("%v with features %v: got (available=%v, reason=%v), want MissingFeature(%v)",
					c.format, feats, got.Available, got.Reason, c.feature)
			}
		}

		// With the required feature the same query is available (CopyDst is in
		// every compressed format's allowed set).
		got := c.format.Capability(TextureFormatUndefined, TextureAspectAll, TextureUsageCopyDst, Features(c.feature))
		if !got.Available || got.Reason != FormatUnavailableNone {
			t.Errorf("%v with its feature: got reason %v, want available", c.format, got.Reason)
		}
	}

	// Non-compressed core formats never require a feature and never fail on one.
	for _, f := range []TextureFormat{TextureFormatRGBA8Unorm, TextureFormatR32Float, TextureFormatDepth16Unorm} {
		if f.requiredFeature() != 0 {
			t.Errorf("%v is core but requiredFeature() = %v", f, f.requiredFeature())
		}
		got := f.Capability(TextureFormatUndefined, TextureAspectAll, TextureUsageCopyDst, 0)
		if got.Reason == FormatUnavailableMissingFeature {
			t.Errorf("%v must not fail on a missing compression feature", f)
		}
	}

	// Depth32FloatStencil8 is the one non-compressed format with a required
	// feature, checked before usage.
	f := TextureFormatDepth32FloatStencil8
	if got := f.Capability(TextureFormatUndefined, TextureAspectDepthOnly, TextureUsageCopyDst, 0); got.Reason != FormatUnavailableMissingFeature {
		t.Errorf("Depth32FloatStencil8 without feature: reason=%v, want MissingFeature", got.Reason)
	}
	if got := f.Capability(TextureFormatUndefined, TextureAspectDepthOnly, TextureUsageCopyDst, Features(FeatureDepth32FloatStencil8)); !got.Available {
		t.Errorf("Depth32FloatStencil8 with feature: reason=%v, want available", got.Reason)
	}
}

// TestCapabilityUsageSupport checks the usage class against the guaranteed and
// feature-gated usage sets, including the zero/unknown-usage guards.
func TestCapabilityUsageSupport(t *testing.T) {
	// Allowed usage sets for representative formats of every group.
	groupCases := []struct {
		name           string
		format         TextureFormat
		feats          Features
		wantAllowed    TextureUsage
		wantDisallowed TextureUsage // a flag the set must not contain
	}{
		{"compressed", TextureFormatBC7RGBAUnorm, Features(FeatureTextureCompressionBC),
			usageCopyAndSample, TextureUsageRenderAttachment},
		{"depth24plus", TextureFormatDepth24Plus, 0,
			usageCopyAndSample, TextureUsageStorageBinding},
		{"render target", TextureFormatRGBA8Unorm, 0,
			usageCopySampleRender, TextureUsageStorageBinding},
		{"full", TextureFormatR8Unorm, 0,
			usageCopySampleStorageRender, TextureUsageNone},
		{"storage only", TextureFormatR32Float, 0,
			usageCopySampleStorage, TextureUsageRenderAttachment},
		{"BGRA no feature", TextureFormatBGRA8Unorm, 0,
			usageCopySampleRender, TextureUsageStorageBinding},
		{"BGRA with feature", TextureFormatBGRA8Unorm, Features(FeatureBGRA8UnormStorage),
			usageCopySampleStorageRender, TextureUsageNone},
		{"RG11 no feature", TextureFormatRG11B10Ufloat, 0,
			usageCopySampleStorage, TextureUsageRenderAttachment},
		{"RG11 with feature", TextureFormatRG11B10Ufloat, Features(FeatureRG11B10UfloatRenderable),
			usageCopySampleStorageRender, TextureUsageNone},
	}
	for _, c := range groupCases {
		got := c.format.Capability(TextureFormatUndefined, TextureAspectAll, TextureUsageCopyDst, c.feats)
		if got.AllowedUsages != c.wantAllowed {
			t.Errorf("%s: AllowedUsages = %b, want %b", c.name, got.AllowedUsages, c.wantAllowed)
		}
		if c.wantDisallowed != TextureUsageNone && got.AllowedUsages.Contains(c.wantDisallowed) {
			t.Errorf("%s: AllowedUsages unexpectedly contains %v", c.name, c.wantDisallowed)
		}

		// Every allowed flag is accepted on its own.
		for _, flag := range []TextureUsage{
			TextureUsageCopySrc, TextureUsageCopyDst, TextureUsageTextureBinding,
			TextureUsageStorageBinding, TextureUsageRenderAttachment,
		} {
			query := c.format.Capability(TextureFormatUndefined, TextureAspectAll, flag, c.feats)
			wantAvailable := c.wantAllowed.Contains(flag)
			if query.Available != wantAvailable {
				t.Errorf("%s usage %v: available=%v, want %v (reason %v)",
					c.name, flag, query.Available, wantAvailable, query.Reason)
			}
			if !wantAvailable && query.Reason != FormatUnavailableUnsupportedUsage {
				t.Errorf("%s usage %v: reason=%v, want UnsupportedUsage", c.name, flag, query.Reason)
			}
		}
	}

	// TextureUsageNone is not a usable set even when everything else is valid.
	for _, f := range []TextureFormat{TextureFormatRGBA8Unorm, TextureFormatBC7RGBAUnorm} {
		got := f.Capability(TextureFormatUndefined, TextureAspectAll, TextureUsageNone, allCapabilityFeatures)
		if got.Available || got.Reason != FormatUnavailableUnsupportedUsage {
			t.Errorf("%v with no usage: reason=%v, want UnsupportedUsage", f, got.Reason)
		}
	}

	// Flags outside the TextureUsage enum are rejected, not masked away.
	got := TextureFormatRGBA8Unorm.Capability(
		TextureFormatUndefined, TextureAspectAll,
		TextureUsageCopyDst|TextureUsage(1<<63), allCapabilityFeatures)
	if got.Available || got.Reason != FormatUnavailableUnsupportedUsage {
		t.Errorf("unknown usage bit: reason=%v, want UnsupportedUsage", got.Reason)
	}

	// A combined set is accepted only when every flag is allowed: adding
	// RENDER_ATTACHMENT to a storage-only format invalidates the whole query.
	bad := TextureFormatR32Float.Capability(
		TextureFormatUndefined, TextureAspectAll,
		TextureUsageCopyDst|TextureUsageRenderAttachment, 0)
	if bad.Available || bad.Reason != FormatUnavailableUnsupportedUsage {
		t.Errorf("storage-only format with render usage: reason=%v, want UnsupportedUsage", bad.Reason)
	}
}

// TestCapabilityEveryNamedFormatReachable proves the usage tables cover the
// whole enum: with the feature a format needs and a usage every format
// supports (CopyDst), every named format is available, and every unknown value
// is not.
func TestCapabilityEveryNamedFormatReachable(t *testing.T) {
	for _, f := range allNamedFormats() {
		aspect := TextureAspectAll
		if f.isCombinedDepthStencil() {
			aspect = TextureAspectDepthOnly
		}
		feats := Features(0)
		if req := f.requiredFeature(); req != 0 {
			feats = Features(req)
		}
		got := f.Capability(TextureFormatUndefined, aspect, TextureUsageCopyDst, feats)
		if !got.Available || got.Reason != FormatUnavailableNone {
			t.Errorf("%v should be reachable with its required feature, got reason %v", f, got.Reason)
		}
		if got.AllowedUsages == 0 {
			t.Errorf("%v has no allowed usage", f)
		}
	}
}

// TestUsageGroupPartitionIsExhaustive guards the membership tables: every named
// format lands in exactly one non-empty usage group, the two feature-gated
// formats keep their guaranteed group, and unknown values land in none.
func TestUsageGroupPartitionIsExhaustive(t *testing.T) {
	seen := make(map[TextureFormat]bool)
	tables := []map[TextureFormat]struct{}{renderUsageFormats, fullUsageFormats, storageUsageFormats}
	for _, table := range tables {
		for f := range table {
			if seen[f] {
				t.Errorf("%v is in more than one usage table", f)
			}
			seen[f] = true
			if usageGroupOf(f) == usageGroupNone {
				t.Errorf("%v is tabled but resolves to no group", f)
			}
		}
	}

	for _, f := range allNamedFormats() {
		if f.IsCompressed() || f == TextureFormatDepth24Plus {
			if usageGroupOf(f) != usageGroupCopySample {
				t.Errorf("%v: want copy/sample group", f)
			}
			continue
		}
		if usageGroupOf(f) == usageGroupNone {
			t.Errorf("%v: known format resolves to no usage group", f)
		}
	}

	for _, f := range []TextureFormat{TextureFormatUndefined, TextureFormat(0xFFFF)} {
		if usageGroupOf(f) != usageGroupNone {
			t.Errorf("%v: unknown format must resolve to no group", f)
		}
		if f.allowedUsages(allCapabilityFeatures) != TextureUsageNone {
			t.Errorf("%v: unknown format must have no allowed usage", f)
		}
	}
}

// TestCapabilityReasonPrecedence pins the fixed check order so a query that
// violates several rules reports one deterministic, documented reason.
func TestCapabilityReasonPrecedence(t *testing.T) {
	// Unknown format beats every other problem.
	got := TextureFormatUndefined.Capability(TextureFormatR8Unorm, TextureAspectDepthOnly,
		TextureUsageRenderAttachment, 0)
	if got.Reason != FormatUnavailableUnknownFormat {
		t.Errorf("precedence: got %v, want UnknownFormat first", got.Reason)
	}

	// Incompatible view is checked before the combined-aspect and usage rules.
	got = TextureFormatDepth32FloatStencil8.Capability(TextureFormatR8Unorm, TextureAspectAll,
		TextureUsageRenderAttachment, allCapabilityFeatures)
	if got.Reason != FormatUnavailableIncompatibleView {
		t.Errorf("precedence: got %v, want IncompatibleView before aspect/usage", got.Reason)
	}

	// Incompatible aspect is checked before the missing feature and usage rules.
	got = TextureFormatDepth32FloatStencil8.Capability(TextureFormatUndefined, TextureAspectAll,
		TextureUsageRenderAttachment, 0)
	if got.Reason != FormatUnavailableIncompatibleAspect {
		t.Errorf("precedence: got %v, want IncompatibleAspect before feature/usage", got.Reason)
	}

	// A missing feature is reported before an unsupported usage.
	got = TextureFormatBC7RGBAUnorm.Capability(TextureFormatUndefined, TextureAspectAll,
		TextureUsageRenderAttachment, 0)
	if got.Reason != FormatUnavailableMissingFeature {
		t.Errorf("precedence: got %v, want MissingFeature before UnsupportedUsage", got.Reason)
	}
}

// TestCapabilityDeterministicAndStateless hammers the query concurrently: the
// same arguments must always return an equal value, and different argument
// tuples must not interfere. Run under -race for the shared read-only tables.
func TestCapabilityDeterministicAndStateless(t *testing.T) {
	type query struct {
		format TextureFormat
		view   TextureFormat
		aspect TextureAspect
		usage  TextureUsage
		feats  Features
	}
	queries := []query{
		{TextureFormatRGBA8Unorm, TextureFormatRGBA8UnormSrgb, TextureAspectAll, TextureUsageCopyDst, 0},
		{TextureFormatBC7RGBAUnorm, TextureFormatUndefined, TextureAspectAll, TextureUsageCopyDst, 0},
		{TextureFormatBC7RGBAUnorm, TextureFormatUndefined, TextureAspectAll, TextureUsageCopyDst, Features(FeatureTextureCompressionBC)},
		{TextureFormatDepth32FloatStencil8, TextureFormatUndefined, TextureAspectDepthOnly, TextureUsageCopyDst, Features(FeatureDepth32FloatStencil8)},
		{TextureFormatR32Float, TextureFormatUndefined, TextureAspectAll, TextureUsageStorageBinding, 0},
		{TextureFormat(0xFFFF), TextureFormatUndefined, TextureAspectAll, TextureUsageCopyDst, 0},
	}

	baseline := make([]FormatCapability, len(queries))
	for i, q := range queries {
		baseline[i] = q.format.Capability(q.view, q.aspect, q.usage, q.feats)
	}

	const goroutines = 32
	const iterations = 200
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < iterations; n++ {
				for i, q := range queries {
					got := q.format.Capability(q.view, q.aspect, q.usage, q.feats)
					if got != baseline[i] {
						t.Errorf("capability result changed across concurrent calls: %v got %+v, want %+v",
							q, got, baseline[i])
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}

// TestFormatUnavailableReasonString covers the reason enum names and the
// unknown fallback.
func TestFormatUnavailableReasonString(t *testing.T) {
	cases := map[FormatUnavailableReason]string{
		FormatUnavailableNone:               "None",
		FormatUnavailableUnknownFormat:      "UnknownFormat",
		FormatUnavailableIncompatibleView:   "IncompatibleView",
		FormatUnavailableUnsupportedUsage:   "UnsupportedUsage",
		FormatUnavailableMissingFeature:     "MissingFeature",
		FormatUnavailableIncompatibleAspect: "IncompatibleAspect",
		FormatUnavailableReason(0xFFFF):     nameUnknown,
	}
	for reason, want := range cases {
		if got := reason.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", reason, got, want)
		}
	}
}

// TestCapabilityEchoesInputs confirms the verdict carries the queried inputs
// back so a caller can log or branch on them without re-threading them.
func TestCapabilityEchoesInputs(t *testing.T) {
	got := TextureFormatRGBA8Unorm.Capability(
		TextureFormatRGBA8UnormSrgb, TextureAspectAll, TextureUsageCopyDst, allCapabilityFeatures)
	if got.Format != TextureFormatRGBA8Unorm ||
		got.ViewFormat != TextureFormatRGBA8UnormSrgb ||
		got.Aspect != TextureAspectAll ||
		got.Usage != TextureUsageCopyDst {
		t.Errorf("input echo mismatch: %+v", got)
	}
}
