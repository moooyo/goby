package archlint

import (
	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/api/httpedge"
	apiv1 "github.com/moooyo/goby/internal/api/v1"
)

// ContractTarget binds one live code-first Go HTTP contract registry to its
// generated OpenAPI 3.1 JSON document and TypeScript SDK definitions on disk.
type ContractTarget struct {
	Name           string
	Prefix         string
	OpenAPIRelPath string
	TSRelPath      string
	Registry       func() *httpedge.Registry
}

// DefaultContractTargets returns the canonical Goby API contract targets.
func DefaultContractTargets() []ContractTarget {
	return []ContractTarget{
		{
			Name:           "v1",
			Prefix:         "V1",
			OpenAPIRelPath: "docs/api/v1-openapi.json",
			TSRelPath:      "web/shared/generated/v1Types.ts",
			Registry:       apiv1.BuildContractRegistry,
		},
		{
			Name:           "admin_v1",
			Prefix:         "AdminV1",
			OpenAPIRelPath: "docs/api/admin-v1-openapi.json",
			TSRelPath:      "web/shared/generated/adminV1Types.ts",
			Registry:       adminapi.BuildContractRegistry,
		},
	}
}
