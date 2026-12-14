# Architecture decision archive

These are historical documents, preserved as written. A status such as “accepted”, “implemented” or “verified” describes its own review point, not the current release. Use the [current architecture](../architecture/README.md) for design, [API specifications](../api/v1-openapi.yaml) for native contracts and the [deployment guide](../../deploy/oci/README.md) for operations. Do not apply these records as a sequence of patches.

## Design history

| Record | Why consult it |
| --- | --- |
| [Clean-room architecture](clean-room-architecture-rfc.md) | Original process and package split |
| [Orthogonal convergence](rfc-v3-orthogonal-convergence.md) | Separation of execution concerns |
| [First-principles consolidation](rfc-v4-first-principles-consolidation.md) | Consolidation of duplicate paths |
| [Production hardening and modularization](rfc-v5-production-hardening-and-modularization.md) | Storage and transaction design rationale |
| [Capability-driven playback](rfc-v6-capability-driven-playback.md) | Source equivalence, playback identity and original release criteria |

## Specialized proposals and evidence

- [Cold-origin decoupling](rfc-cold-origin-decoupling.md)
- [Structured media framing](rfc-mediaframe-v1.md)
- [Tantivy projection](rfc-tantivy-search.md)
- [Direct libplacebo and proposed Vulkan evolution](rfc-direct-libplacebo-pipeline.md)
- [Playback implementation and verification](rfc-v6-verification.md)
- [Release-gate follow-up](rfc-v6-release-evidence.md)
