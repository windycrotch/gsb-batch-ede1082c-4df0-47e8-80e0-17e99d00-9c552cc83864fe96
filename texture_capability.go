package gputypes

// Unified texture format capability query.
//
// The individual format helpers — BlockDimensions, BlockCopySize(Aspect),
// IsCompressed, IsSrgb, SampleType, ComponentsWithAspect and the depth/stencil
// predicates — each answer one narrow question, so a caller that wants to know
// whether a texture can be created and viewed with a given usage has to call
// several of them and assemble the verdict itself. It then gets that assembly
// wrong in two places that only fail later, at pipeline creation:
//
//   - a view format that is neither the texture format nor its sRGB twin, and
//   - a compressed format on an adapter without the matching compression feature.
//
// Capability bundles the checks the WebGPU spec performs for
// createTexture / createTextureView into one call and classifies every
// "not available" answer so the caller can pick a different degradation for an
// unknown format, an incompatible view, an unsupported usage and an adapter
// that lacks a feature.
//
// Everything here is a pure function of its arguments. There is no package
// level cache and no lazy initialization, so the same (format, view format,
// aspect, usage, features) tuple returns an identical result on every call,
// including concurrent calls. Queries of known formats mutate no global state.

// FormatUnavailableReason explains why Capability could not make a format
// available. FormatUnavailableNone means the format is available; every other
// value is one of the failure classes a caller may degrade differently.
type FormatUnavailableReason uint32

const (
	// FormatUnavailableNone means the format is available: every check passed.
	FormatUnavailableNone FormatUnavailableReason = iota
	// FormatUnavailableUnknownFormat means the texture format itself is
	// TextureFormatUndefined or a value outside the TextureFormat enum.
	FormatUnavailableUnknownFormat
	// FormatUnavailableIncompatibleView means the view format is neither the
	// texture format nor its sRGB-linear twin (the only reinterpretation
	// WebGPU permits).
	FormatUnavailableIncompatibleView
	// FormatUnavailableUnsupportedUsage means one of the requested usage flags
	// is not in the usage set the format allows (guaranteed, plus the feature
	// gated storage/renderable usages the given features enable).
	FormatUnavailableUnsupportedUsage
	// FormatUnavailableMissingFeature means the adapter features do not include
	// a feature the format requires: the compression feature of a compressed
	// format, or Depth32FloatStencil8 for the format of that name.
	// Non-compressed, core formats never fail for this reason.
	FormatUnavailableMissingFeature
	// FormatUnavailableIncompatibleAspect means the format is a combined
	// depth/stencil format and the aspect selects all aspects; a view of such a
	// format must pick exactly one of DepthOnly or StencilOnly.
	FormatUnavailableIncompatibleAspect
)

// String returns the reason name.
func (r FormatUnavailableReason) String() string {
	switch r {
	case FormatUnavailableNone:
		return "None"
	case FormatUnavailableUnknownFormat:
		return "UnknownFormat"
	case FormatUnavailableIncompatibleView:
		return "IncompatibleView"
	case FormatUnavailableUnsupportedUsage:
		return "UnsupportedUsage"
	case FormatUnavailableMissingFeature:
		return "MissingFeature"
	case FormatUnavailableIncompatibleAspect:
		return "IncompatibleAspect"
	default:
		return nameUnknown
	}
}

// FormatCapability is the verdict of TextureFormat.Capability: whether a
// texture of Format may be created with Usage and viewed as ViewFormat, plus
// the per-block and sampling facts the caller would otherwise gather from the
// individual helpers.
//
// On an unavailable result BlockWidth, BlockHeight and Components still
// describe the format (they are independent of the failure), but
// BlockCopySize and SampleType are zero when the aspect makes them undefined
// rather than carrying a value the caller could mistake for a valid size.
type FormatCapability struct {
	// Available is true exactly when Reason is FormatUnavailableNone.
	Available bool
	// Reason classifies why the format is unavailable; FormatUnavailableNone
	// when Available.
	Reason FormatUnavailableReason

	// Format is the queried texture format.
	Format TextureFormat
	// ViewFormat is the queried view format.
	ViewFormat TextureFormat
	// Aspect is the queried texture aspect.
	Aspect TextureAspect
	// Usage is the requested combination of texture usage flags.
	Usage TextureUsage

	// AllowedUsages is every usage flag the format supports on an adapter with
	// the queried features: its guaranteed usage set plus the feature gated
	// storage and renderable usages. It is zero for an unknown format.
	AllowedUsages TextureUsage
	// RequiredFeature is the feature the format needs the adapter to expose,
	// or zero for every format that is in the WebGPU core set. Compressed
	// formats name their compression feature and Depth32FloatStencil8 names
	// FeatureDepth32FloatStencil8.
	RequiredFeature Feature

	// BlockWidth and BlockHeight are the texel block dimensions
	// (BlockDimensions): 1x1 for every uncompressed format.
	BlockWidth uint32
	// BlockHeight is the height of one texel block.
	BlockHeight uint32
	// BlockCopySize is the bytes one texel block occupies for the queried
	// aspect. It is 0 when BlockCopySizeOK is false, never an implicit zero the
	// caller could read as a valid size.
	BlockCopySize uint32
	// BlockCopySizeOK mirrors the ok returned by BlockCopySizeAspect: false
	// where the per-aspect copy size is undefined (a combined depth/stencil
	// format queried on all aspects, or Depth24Plus).
	BlockCopySizeOK bool
	// SampleType is the sample type through the queried aspect
	// (TextureSampleTypeUndefined when SampleTypeOK is false).
	SampleType TextureSampleType
	// SampleTypeOK mirrors the ok returned by SampleType: false for a combined
	// depth/stencil format queried on all aspects and for unknown formats.
	SampleTypeOK bool
	// Components is the component count for the queried aspect
	// (ComponentsWithAspect).
	Components uint8
}

// Capability reports whether a texture of format f may be created with usage
// and then viewed as viewFormat through aspect, given the adapter (device)
// features. It is the single entry point that replaces hand-assembled calls to
// the block size, sample type, component and depth/stencil helpers.
//
// viewFormat of TextureFormatUndefined means a view whose format defaults to
// the texture format, and is always view-compatible. Any other view format
// must equal f or its sRGB-linear twin (the same format with only the sRGB
// suffix added or removed); anything else is FormatUnavailableIncompatibleView.
//
// aspect matters only for the combined depth/stencil formats. They require
// TextureAspectDepthOnly or TextureAspectStencilOnly; TextureAspectAll and
// TextureAspectUndefined fail with FormatUnavailableIncompatibleAspect instead
// of returning an all-aspects block size or sample type of zero. The zero
// TextureAspectUndefined is otherwise treated like TextureAspectAll, matching
// the other helpers.
//
// usage is a set of flags; it is supported when every set flag is in the
// format's allowed usage set for the given features. TextureUsageNone is not a
// usable set and fails with FormatUnavailableUnsupportedUsage, mirroring the
// WebGPU requirement that a texture declare at least one usage, as do flags
// outside the TextureUsage enum.
//
// A compressed format (BC, ETC2/EAC, ASTC) additionally requires its
// compression feature in features, and Depth32FloatStencil8 requires
// FeatureDepth32FloatStencil8; without it the reason is
// FormatUnavailableMissingFeature. Core, non-compressed formats never fail for
// a missing feature.
//
// The checks run in a fixed order — known format, view compatibility, combined
// aspect, adapter feature, usage — so a format that fails several of them
// reports one stable reason. The result is a pure function of the arguments:
// repeated and concurrent queries return equal values and no query changes
// package state.
func (f TextureFormat) Capability(viewFormat TextureFormat, aspect TextureAspect, usage TextureUsage, features Features) FormatCapability {
	result := FormatCapability{
		Format:     f,
		ViewFormat: viewFormat,
		Aspect:     aspect,
		Usage:      usage,
	}

	if !f.isKnown() {
		result.Reason = FormatUnavailableUnknownFormat
		return result
	}

	// Block facts are independent of the failure reason; fill them for every
	// known format so the result stays useful even on a failed query.
	result.BlockWidth, result.BlockHeight = f.BlockDimensions()
	result.RequiredFeature = f.requiredFeature()
	result.AllowedUsages = f.allowedUsages(features)
	result.Components = f.ComponentsWithAspect(aspect)
	result.BlockCopySize, result.BlockCopySizeOK = f.BlockCopySizeAspect(aspect)
	result.SampleType, result.SampleTypeOK = f.SampleType(aspect, features)

	if !viewFormatsCompatible(f, viewFormat) {
		result.Reason = FormatUnavailableIncompatibleView
		return result
	}

	if f.isCombinedDepthStencil() && aspect != TextureAspectDepthOnly && aspect != TextureAspectStencilOnly {
		// All and Undefined both name "every aspect"; neither has a single
		// block size or sample type, and the helpers above already report
		// BlockCopySizeOK / SampleTypeOK false.
		result.Reason = FormatUnavailableIncompatibleAspect
		return result
	}

	if result.RequiredFeature != 0 && !features.Contains(result.RequiredFeature) {
		result.Reason = FormatUnavailableMissingFeature
		return result
	}

	if usage == TextureUsageNone || usage.ContainsUnknownBits() || usage&^result.AllowedUsages != 0 {
		result.Reason = FormatUnavailableUnsupportedUsage
		return result
	}

	result.Available = true
	result.Reason = FormatUnavailableNone
	return result
}

// viewFormatsCompatible reports whether a texture of textureFormat may expose
// a view of viewFormat. An undefined view format defaults to the texture
// format. Otherwise WebGPU only allows the same format or the same format with
// the sRGB suffix added or removed, so the two are compatible exactly when
// they share a linear (non-sRGB) form.
func viewFormatsCompatible(textureFormat, viewFormat TextureFormat) bool {
	if viewFormat == TextureFormatUndefined || viewFormat == textureFormat {
		return true
	}
	return viewFormat.RemoveSrgbSuffix() == textureFormat.RemoveSrgbSuffix()
}

// isCombinedDepthStencil reports whether f carries both a depth and a stencil
// aspect, the formats whose all-aspects block size and sample type are
// undefined. Single-aspect depth or stencil formats are not combined.
func (f TextureFormat) isCombinedDepthStencil() bool {
	switch f {
	case TextureFormatDepth24PlusStencil8, TextureFormatDepth32FloatStencil8:
		return true
	default:
		return false
	}
}

// The compressed families occupy contiguous, gap-free enum ranges:
// BC 0x32..0x3F, ETC2/EAC 0x40..0x49, ASTC 0x4A..0x65 (see texture.go).

func (f TextureFormat) isBCFormat() bool {
	return f >= TextureFormatBC1RGBAUnorm && f <= TextureFormatBC7RGBAUnormSrgb
}

func (f TextureFormat) isETC2Format() bool {
	return f >= TextureFormatETC2RGB8Unorm && f <= TextureFormatEACRG11Snorm
}

func (f TextureFormat) isASTCFormat() bool {
	return f >= TextureFormatASTC4x4Unorm && f <= TextureFormatASTC12x12UnormSrgb
}

// requiredFeature maps a format to the device feature it needs the adapter to
// expose, returning zero for every format in the WebGPU core set.
func (f TextureFormat) requiredFeature() Feature {
	switch {
	case f.isBCFormat():
		return FeatureTextureCompressionBC
	case f.isETC2Format():
		return FeatureTextureCompressionETC2
	case f.isASTCFormat():
		return FeatureTextureCompressionASTC
	case f == TextureFormatDepth32FloatStencil8:
		return FeatureDepth32FloatStencil8
	default:
		return 0
	}
}

// Reusable usage sets. Their values combine the existing TextureUsage
// constants, so this introduces no new constant values; it only groups the
// flags the WebGPU format feature tables use.
var (
	// usageCopyAndSample: every compressed format and the depth-only formats.
	usageCopyAndSample = TextureUsageCopySrc | TextureUsageCopyDst | TextureUsageTextureBinding
	// usageCopySampleRender: renderable formats that are not writable storage.
	usageCopySampleRender = usageCopyAndSample | TextureUsageRenderAttachment
	// usageCopySampleStorage: integer/float formats that are storage writable
	// but cannot be render attachments.
	usageCopySampleStorage = usageCopyAndSample | TextureUsageStorageBinding
	// usageCopySampleStorageRender: the regular color formats with every usage.
	usageCopySampleStorageRender = usageCopyAndSample | TextureUsageStorageBinding | TextureUsageRenderAttachment
)

// formatUsageGroup partitions the known formats by their guaranteed usage set,
// the way Rust wgpu-types groups them in guaranteed_format_features. Feature
// gated additions (BGRA8Unorm storage, RG11B10Ufloat renderability) are applied
// on top in allowedUsages.
type formatUsageGroup uint8

const (
	usageGroupNone formatUsageGroup = iota
	// usageGroupCopySample: copies and texture binding only.
	usageGroupCopySample
	// usageGroupRender: copy/sample plus render attachment.
	usageGroupRender
	// usageGroupStorage: copy/sample plus storage binding.
	usageGroupStorage
	// usageGroupFull: copy/sample plus storage binding and render attachment.
	usageGroupFull
)

// Usage-group membership of the uncompressed formats. The three compressed
// families use the contiguous enum ranges in isBCFormat/isETC2Format/isASTCFormat
// instead of a table. These maps are filled once at package initialization and
// never mutated afterwards, so reading them is stateless: a query takes no lock
// and cannot observe a half-built or changing table, and concurrent Capability
// calls see identical membership. They mirror the Rust wgpu-types
// guaranteed_format_features grouping and are exhaustiveness-tested against
// every named TextureFormat in texture_capability_test.go.
var (
	// renderUsageFormats support copy/sample and render attachment, with no
	// guaranteed storage binding (BGRA8Unorm's is feature gated).
	renderUsageFormats = map[TextureFormat]struct{}{
		TextureFormatRGBA8Unorm: {}, TextureFormatRGBA8UnormSrgb: {},
		TextureFormatRGBA8Snorm: {},
		TextureFormatBGRA8Unorm: {}, TextureFormatBGRA8UnormSrgb: {},
		TextureFormatRGB10A2Unorm: {},
		TextureFormatRGBA16Unorm:  {}, TextureFormatRGBA16Snorm: {},
		TextureFormatStencil8:             {},
		TextureFormatDepth16Unorm:         {},
		TextureFormatDepth24PlusStencil8:  {},
		TextureFormatDepth32Float:         {},
		TextureFormatDepth32FloatStencil8: {},
	}
	// fullUsageFormats support copy/sample, storage binding and render
	// attachment: the R/RG normalized and 16-bit formats.
	fullUsageFormats = map[TextureFormat]struct{}{
		TextureFormatR8Unorm: {}, TextureFormatR8Snorm: {},
		TextureFormatR16Unorm: {}, TextureFormatR16Snorm: {},
		TextureFormatRG8Unorm: {}, TextureFormatRG8Snorm: {},
		TextureFormatRG16Unorm: {}, TextureFormatRG16Snorm: {},
	}
	// storageUsageFormats support copy/sample and storage binding but are not
	// render targets. RG11B10Ufloat's render attachment usage is feature gated
	// in allowedUsages.
	storageUsageFormats = map[TextureFormat]struct{}{
		TextureFormatR8Uint: {}, TextureFormatR8Sint: {},
		TextureFormatR16Uint: {}, TextureFormatR16Sint: {}, TextureFormatR16Float: {},
		TextureFormatRG8Uint: {}, TextureFormatRG8Sint: {},
		TextureFormatR32Float: {}, TextureFormatR32Uint: {}, TextureFormatR32Sint: {},
		TextureFormatRG16Uint: {}, TextureFormatRG16Sint: {}, TextureFormatRG16Float: {},
		TextureFormatRGBA8Uint: {}, TextureFormatRGBA8Sint: {},
		TextureFormatRGB10A2Uint: {}, TextureFormatRGB9E5Ufloat: {},
		TextureFormatRG11B10Ufloat: {},
		TextureFormatRG32Float:     {}, TextureFormatRG32Uint: {}, TextureFormatRG32Sint: {},
		TextureFormatRGBA16Uint: {}, TextureFormatRGBA16Sint: {}, TextureFormatRGBA16Float: {},
		TextureFormatRGBA32Float: {}, TextureFormatRGBA32Uint: {}, TextureFormatRGBA32Sint: {},
	}
)

// usageGroupOf maps a format to its guaranteed usage group. Compressed formats
// share a contiguous enum range per family, so the three families collapse to
// one range check each; every other group is a table lookup.
func usageGroupOf(f TextureFormat) formatUsageGroup {
	if f.isBCFormat() || f.isETC2Format() || f.isASTCFormat() || f == TextureFormatDepth24Plus {
		// Copies and texture binding only.
		return usageGroupCopySample
	}
	if _, ok := renderUsageFormats[f]; ok {
		return usageGroupRender
	}
	if _, ok := fullUsageFormats[f]; ok {
		return usageGroupFull
	}
	if _, ok := storageUsageFormats[f]; ok {
		return usageGroupStorage
	}
	// TextureFormatUndefined and values outside the enum have no usage.
	return usageGroupNone
}

// allowedUsages returns the usage flags f permits on an adapter with features:
// its guaranteed set plus the feature gated storage/renderable usages. It
// mirrors the guaranteed and feature-dependent format feature tables of Rust
// wgpu-types (TextureFormat::guaranteed_format_features and features). Unknown
// formats have no allowed usage.
func (f TextureFormat) allowedUsages(features Features) TextureUsage {
	usages := usageGroupOf(f).baseUsages()
	// BGRA8Unorm gains STORAGE_BINDING only with BGRA8UnormStorage.
	if f == TextureFormatBGRA8Unorm && features.Contains(FeatureBGRA8UnormStorage) {
		usages |= TextureUsageStorageBinding
	}
	// RG11B10Ufloat gains RENDER_ATTACHMENT only with its renderable feature.
	if f == TextureFormatRG11B10Ufloat && features.Contains(FeatureRG11B10UfloatRenderable) {
		usages |= TextureUsageRenderAttachment
	}
	return usages
}

// baseUsages maps a usage group to its guaranteed set of TextureUsage flags.
func (g formatUsageGroup) baseUsages() TextureUsage {
	switch g {
	case usageGroupCopySample:
		return usageCopyAndSample
	case usageGroupRender:
		return usageCopySampleRender
	case usageGroupStorage:
		return usageCopySampleStorage
	case usageGroupFull:
		return usageCopySampleStorageRender
	default:
		return TextureUsageNone
	}
}
