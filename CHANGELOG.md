# Changelog

All notable changes to gputypes will be documented in this file.

## [Unreleased]

### Added

- **`TextureFormat.Capability(viewFormat, aspect, usage, features)`** — one unified entry point for the
  question "can a texture of this format be created with this usage and viewed as this format on this adapter?",
  replacing the hand-assembled calls to `BlockDimensions`, `BlockCopySize(Aspect)`, `IsCompressed`, `IsSrgb`,
  `SampleType`, `ComponentsWithAspect` and the depth/stencil predicates that callers had to combine themselves.
  It returns a `FormatCapability` verdict (`Available` plus `Reason`, the block size/dimensions, per-aspect
  copy size and sample type, component count, allowed usages and required feature) and classifies every
  unavailable result through the new `FormatUnavailableReason` enum so callers can degrade differently per cause:
  - `FormatUnavailableUnknownFormat` — `TextureFormatUndefined` or a value outside the enum, checked first;
  - `FormatUnavailableIncompatibleView` — the view format is not the texture format or its sRGB-linear twin;
  - `FormatUnavailableIncompatibleAspect` — a combined depth/stencil format queried on all aspects, which has no
    single block size or sample type (single aspects still return their per-aspect facts, never a zero value);
  - `FormatUnavailableMissingFeature` — a compressed format without its BC/ETC2/ASTC feature, or
    `Depth32FloatStencil8` without `FeatureDepth32FloatStencil8`; non-compressed core formats never fail here;
  - `FormatUnavailableUnsupportedUsage` — a requested usage flag outside the format's guaranteed plus
    feature-gated usage set (including `TextureUsageNone` and unknown usage bits).
  The check order is fixed, so a query that violates several rules reports one stable reason. The result is a
  pure function of its arguments: there is no query-time cache or lazy state, repeated and concurrent calls
  return identical values and queries mutate no global state. Additive: no format enum is added and no existing
  constant value changes; every embedded fact is asserted equal to the existing helpers for every named format,
  aspect and an empty/full feature set, and the new file has 100% statement coverage.

## [v0.9.2] - 2026-11-22

### Added

- **`AdapterIdentity`** — the hardware identity a backend can report for a GPU, as a separate value next to
  `AdapterInfo`: `DeviceUUID` (the Vulkan 16-byte device UUID, with `String()` and the NVML-form `NVMLString()`),
  `PCIBusID` (the PCI slot locator from `VK_EXT_pci_bus_info`, with the lowercase canonical `String()` and the
  NVML-form `NVMLString()`), `AdapterLUID` (the session-local Windows LUID, the same 64-bit value Vulkan reports as
  `deviceLUID`) and `MetalRegistryID` (the instance-local Metal registry ID). Every field may be absent — the
  all-zero value means "not reported", never an error — and the lifetime promise is per identifier: the UUID and
  the PCI locator are persistent, the LUID changes on reboot, driver update or adapter disable, and the Metal
  registry ID is not constant across reboots. `AdapterInfo` is unchanged: the WebGPU specification defines no
  per-device identifier, so identity is a native extension surface kept separate from the spec-shaped metadata.

## [v0.9.1] - 2026-11-15

### Changed

- **`DefaultInstanceDescriptor().Backends` is `BackendsAll`** (was `BackendsPrimary`): the default set is every
  hardware backend, GL included, and never software. GL has been registered by default since gogpu/wgpu v0.34.14,
  but its default mask excluded it; ADR-083 of gogpu/wgpu makes `BackendsAll` the default mask for the v0.35.0
  selection contract. Software stays explicit-only: `BackendsAll` does not contain `BackendsSoftware`.

## [v0.9.0] - 2026-11-15

### Added

- **`BackendSoftware` and `BackendsSoftware`** — the Pure Go software renderer enters the backend set.
  `BackendSoftware = 6` is outside Rust wgpu-types' 0..5; `BackendsSoftware = 1 << 6 = 64` is its flag, so the
  invariant `BackendsX == 1 << BackendX` holds for every pair and `Contains(BackendSoftware)` answers true for a
  software mask. Software is deliberately outside `BackendsAll`: it is selected explicitly, never by the default
  set.

### Changed

- **BREAKING: `Backends` is a `uint32`** (was `uint8`), as Rust wgpu-types' `Backends` is, so the set has room to
  grow. Source-compatible for code that uses the named constants or assigns them to `gputypes.Backends` fields;
  only an explicit `uint8` conversion of a mask breaks. The `Backend` constants are now explicit values instead of
  `iota`: the numbers are unchanged, and an added constant can no longer renumber the existing ones.
- **CI.** Pull requests and pushes to main now run the tests with the race detector on Linux, macOS and Windows with Go oldstable and stable, the tests at the `go.mod` minimum, a 32-bit (386) build and test, golangci-lint, gofmt and `go mod tidy` checks, and govulncheck. Before, gputypes had no CI.
- **Internal, no behavior change:** `TextureFormat.String`, `VertexFormat.String` and `BlendFactor.String` read their names from tables, the String methods share named constants for "Unknown", "Undefined" and "None", and the texture format helpers spell out their fallback as a `default` case. Every String result for the values 0–1023 was compared before and after.

## [v0.8.2] - 2026-11-02

### Added

- **Texture format helpers** ported from Rust wgpu-types (`wgpu-types/src/texture/format.rs`). They complete the ADR-076 D1 helper set that texture-copy and view-format validation needs. Additive: no value of any existing constant changes.
  - `TextureFormat.BlockDimensions()` and `IsCompressed()`: texel block size (BC and ETC2/EAC 4x4, ASTC as named, everything else 1x1).
  - `TextureFormat.BlockCopySizeAspect(aspect)`: the copy footprint of one aspect, `(size, ok)`. Stencil of `Depth24PlusStencil8` and `Depth32FloatStencil8` is 1, depth of `Depth32FloatStencil8` is 4, and `ok` is false where Rust returns `None` (for example `Depth24Plus`).
  - `TextureFormat.SampleType(aspect, features)`: the sample type for an aspect; `FeatureFloat32Filterable` makes the 32-bit float formats filterable.
  - `TextureFormat.Components()` and `ComponentsWithAspect(aspect)`.
  - `TextureFormat.RemoveSrgbSuffix()` and `AddSrgbSuffix()`.
  - Exhaustive table tests cover every `TextureFormat`; a guard fails when a format has no row.
- `BlockCopySize()` is unchanged. Its doc comment now says it returns 0 for formats whose copy size depends on the aspect and points to `BlockCopySizeAspect`.
- ADR-076 D2 (`TextureBindingViewDimension`) is not part of this release; it is planned with wgpu v0.35.0.


## [v0.8.1] - 2026-11-02

### Added

- **Shader capability features** for naga v0.21.0. Twelve `Feature` members, one per shader capability that Rust wgpu gates on a feature (wgpu-naga-bridge `features_to_naga_capabilities`). naga v0.21.0 refuses shaders that use these capabilities unless the device has the feature: `FeaturePrimitiveIndex`, `FeatureClipDistances`, `FeatureShaderEarlyDepthTest`, `FeatureShaderInt64`, `FeatureShaderInt64AtomicMinMax`, `FeatureShaderInt64AtomicAllOps`, `FeatureShaderFloat32Atomic`, `FeatureShaderI16`, `FeatureShaderBarycentrics`, `FeatureShaderPerVertex`, `FeatureSubgroupVertex`, `FeatureShaderDrawIndex`. They are appended after `FeatureRayTracingPipelines` (bits 25-36), so existing values do not change. A test pins the bits and names.

### Changed

- `Feature.String()` reads its names from a table keyed by the constants instead of a switch. A new test fails when a member of the const block has no name. Names and the `"Unknown"` result for other values are unchanged.

### Fixed

- Two staticcheck QF1001 findings in `downlevel_test.go` reported by current golangci-lint.

## [v0.8.0] - 2026-08-31

### Added

- **Viewport, ScissorRect** (ADR-072) — shared geometry structs for viewport transformation and scissor clipping. Added to `geometry.go` alongside existing `Extent3D` and `Origin3D`. Maps 1:1 to VkViewport/MTLViewport/D3D12_VIEWPORT (viewport) and MTLScissorRect/VkRect2D (scissor). Go has no named arguments — struct params prevent silent swap bugs for 4-6 same-type positional params.
- **DrawArgs, DrawIndexedArgs** (ADR-072) — draw call parameter structs in new `draw.go`. Field order byte-identical to VkDrawIndirectCommand/D3D12_DRAW_ARGUMENTS (draw) and VkDrawIndexedIndirectCommand/D3D12_DRAW_INDEXED_ARGUMENTS (draw indexed). Enables zero-copy indirect draw buffer use. `BaseVertex` is `int32` (signed, matching Vulkan spec).
- Layout verification tests (`geometry_test.go`, `draw_test.go`) — `unsafe.Sizeof` and `unsafe.Offsetof` validate GPU ABI compatibility.

## [v0.7.0] - 2026-08-30

### Added

- **DownlevelCapabilities** (ADR-071) — tracks backend capabilities for graceful degradation on non-conformant adapters (GLES 3.0, CPU software rasterizer). The W3C WebGPU spec excludes non-conformant adapters from `requestAdapter()` — as a native Go library, we degrade gracefully instead of refusing to run. Matches Rust wgpu-types `DownlevelCapabilities`.
  - `DownlevelFlags` type (`uint32`) with 27 flag constants at explicit `1 << N` bit positions matching Rust wgpu-types (`limits.rs:1102-1246`). NOT iota — binary Rust compatibility.
  - `DownlevelCapabilities` struct with 3 fields: `Flags DownlevelFlags`, `Limits DownlevelLimits`, `ShaderModel ShaderModel` (matches Rust `limits.rs:1056-1063`)
  - `DownlevelLimits` empty struct (reserved for future, matches Rust `limits.rs:1044`)
  - `ShaderModel` named type with `ShaderModelSm2` (2), `ShaderModelSm4` (4), `ShaderModelSm5` (5) constants
  - `Contains()` method on `DownlevelFlags`
  - `DownlevelFlagsAll()` — all 27 bits set
  - `DownlevelFlagsCompliant()` — all flags minus AnisotropicFiltering (WebGPU compliance, matches Rust `limits.rs:1249-1257`)
  - `DefaultDownlevelCapabilities()` — all flags + Sm5 (matches Rust Default impl, `limits.rs:1065-1072`)
  - `IsWebGPUCompliant()` method — checks compliant flags + default limits + ShaderModel >= Sm5 (matches Rust `limits.rs:1075-1085`)
  - `String()` methods on `DownlevelFlags` and `ShaderModel`
  - 379 lines of tests covering all bit positions, Contains, All, Compliant, IsWebGPUCompliant (8 sub-cases), ShaderModel ordering

### Changed

- **`DownlevelLimits()` renamed to `DownlevelDefaultLimits()`** — avoids name conflict with the new `DownlevelLimits` struct

## [v0.6.0] - 2026-08-27

### Added

- **Ray Tracing types** (experimental, matching Rust wgpu `EXPERIMENTAL_RAY_QUERY`):
  - `ray_tracing.go`: `AccelerationStructureUpdateMode`, `AccelerationStructureCopyMode`, `AccelerationStructureType` enums
  - `AccelerationStructureFlags` bitflags (7 flags: AllowUpdate, AllowCompaction, PreferFastTrace, PreferFastBuild, LowMemory, UseTransform, AllowRayHitVertexReturn)
  - `AccelerationStructureGeometryFlags` bitflags (Opaque, NoDuplicateAnyHitInvocation)
  - `BlasTriangleGeometrySizeDescriptor`, `BlasAABBGeometrySizeDescriptor`, `BlasGeometrySizeDescriptors`
  - `CreateBlasDescriptor`, `CreateTlasDescriptor`
  - `AccelerationStructureBindingLayout` (for bind group layouts)
  - Constants: `AABBGeometryMinStride` (24), `TransformBufferAlignment` (16), `InstanceBufferAlignment` (16)
- **Feature flags** (bits 20-24): `FeatureRayQuery`, `FeatureRayHitVertexReturn`, `FeatureExtendedASVertexFormats`, `FeatureASBindingArray`, `FeatureRayTracingPipelines`
- **Buffer usage flags** (bits 11-14): `BufferUsageAccelerationStructureScratch`, `BufferUsageBlasInput`, `BufferUsageTlasInput`, `BufferUsageAccelerationStructureQuery`
- **Limits fields** (8): `MaxBlasPrimitiveCount`, `MaxBlasGeometryCount`, `MaxTlasInstanceCount`, `MaxAccelerationStructuresPerShaderStage`, `MaxBuffersAndAccelerationStructuresPerShaderStage`, `MaxBindingArrayAccelerationStructureElementsPerShaderStage`, `MaxRayDispatchCount`, `MaxRayRecursionDepth`
- **BindGroupLayoutEntry**: `AccelerationStructure *AccelerationStructureBindingLayout` field
- **Tests**: feature bit position verification, no-overlap with existing bits, buffer usage hex values, flags Contains(), constants validation

**Note:** Ray tracing is experimental — not in the W3C WebGPU spec (Milestone 4+, blocked on bindless). Matches Rust wgpu's experimental approach. Feature-gated: all RT operations require `FeatureRayQuery` to be enabled on the device.

## [v0.5.2] - 2026-08-11

### Fixed

- **`Features.Contains`** — now requires all queried bits, not just any overlap (#6, @besmpl)
  - Aligns with `BufferUsage`, `TextureUsage`, `ShaderStage` (all use all-bits containment)
  - Matches Rust `bitflags::contains` semantics
  - Zero-bit queries return true (empty set is subset of everything)

## [v0.5.1] - 2026-06-28

### Fixed

- **`TextureFormat.BlockCopySize() uint32`** — canonical bytes-per-texel-block method on TextureFormat. Eliminates 3 independent buggy implementations across wgpu, gogpu, and gg (each had different wrong values — e.g., RG16 returned 8 instead of 4 in gogpu). Covers all 87 defined formats, verified against Rust wgpu-types `block_copy_size`. Returns 0 for implementation-defined formats (Depth24Plus). Table-driven tests with completeness guard.

## [v0.5.0] - 2026-04-21

### Changed (BREAKING)

- **PrimitiveTopology**: zero value is now `PrimitiveTopologyTriangleList` (was `PrimitiveTopologyUndefined`). Enum values renumbered: TriangleList=0, PointList=1, LineList=2, LineStrip=3, TriangleStrip=4. Removed `PrimitiveTopologyUndefined`.
- **FrontFace**: zero value is now `FrontFaceCCW` (was `FrontFaceUndefined`). Enum values renumbered: CCW=0, CW=1. Removed `FrontFaceUndefined`.
- **CullMode**: zero value is now `CullModeNone` (was `CullModeUndefined`). Enum values renumbered: None=0, Front=1, Back=2. Removed `CullModeUndefined`.
- **`DefaultPrimitiveState()`** now returns `PrimitiveState{}` — the zero value IS the WebGPU spec default. Function kept for explicit documentation and parity with other Default*State helpers.

**Why:** Go zero value of `PrimitiveState{}` is now a fully valid WebGPU-spec-default configuration. No normalization pass needed. Eliminates the class of bugs where `Undefined` sentinel values leak into HAL backends.

**Migration:** downstream repos (wgpu, gogpu, gg) must update HAL enum→API mapping tables. `*Undefined` constants no longer exist — remove any references or `switch` cases.

## [v0.4.0] - 2026-04-03

### Added

- **BlendComponent.UsesConstant()** — returns true if the blend component uses
  `BlendFactorConstant` or `BlendFactorOneMinusConstant` in either `SrcFactor` or
  `DstFactor`. Used by wgpu for draw-time validation that `SetBlendConstant()` has
  been called when the pipeline requires it. Matches Rust wgpu-types
  `BlendComponent::uses_constant()`.

## [v0.3.0] - 2026-03-10

### Added

- **TextureUsage.ContainsUnknownBits()** — returns true if the usage contains
  any unknown flags. Follows the same pattern as `BufferUsage.ContainsUnknownBits()`.
  Used by wgpu core validation layer for texture descriptor validation.

## [v0.2.0] - 2026-01-29

### Changed

- **webgpu.h compliance**: All enum values now use explicit hex constants matching the official WebGPU C header specification
  - TextureFormat: 97 formats with spec-compliant values (0x00000000 - 0x00000060)
  - BufferUsage: Explicit bit flags matching WebGPU spec
  - TextureUsage: Explicit bit flags matching WebGPU spec
  - LoadOp, StoreOp: Spec-compliant values
  - BlendFactor, BlendOperation: Spec-compliant values
  - AddressMode, FilterMode: Spec-compliant values
  - VertexFormat: 31 formats with spec-compliant values
  - PresentMode, CompositeAlphaMode: Spec-compliant values

### Migration

Values changed from iota-based to explicit webgpu.h values. This ensures:
- Binary compatibility with wgpu-native and other WebGPU implementations
- Correct serialization/deserialization of GPU descriptors
- Interoperability with C/Rust WebGPU code

If you were relying on specific numeric values, they may have changed. Use the named constants.

## [v0.1.0] - 2026-01-29

### Added

- Initial release with WebGPU type definitions
- **Texture types**: TextureFormat (97 formats including BC, ETC2, ASTC), TextureUsage, TextureDimension, TextureViewDimension, TextureAspect, TextureSampleType
- **Buffer types**: BufferUsage, BufferBindingType, BufferDescriptor, IndexFormat
- **Sampler types**: AddressMode, FilterMode, MipmapFilterMode, CompareFunction, SamplerDescriptor
- **Render types**: LoadOp, StoreOp, BlendState, BlendFactor, BlendOperation, ColorWriteMask, RenderPassDescriptor
- **Shader types**: ShaderStage, ShaderSource (WGSL, SPIR-V, GLSL)
- **Vertex types**: VertexFormat (31 formats), VertexStepMode, VertexBufferLayout
- **Binding types**: BindGroupLayoutEntry, BindGroupEntry, BufferBindingLayout, TextureBindingLayout
- **Adapter types**: DeviceType, Backend, PowerPreference, AdapterInfo
- **Surface types**: PresentMode, CompositeAlphaMode, SurfaceConfiguration
- **Limits & Features**: Full WebGPU limits struct, feature flags
- **Geometry types**: Extent3D, Origin3D, Color
