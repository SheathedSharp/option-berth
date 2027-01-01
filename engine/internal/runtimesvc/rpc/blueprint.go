package rpc

const CapabilityBlueprint = "blueprint"

type BlueprintTarget struct {
	Worktree   string `json:"worktree"`
	Repository string `json:"repository"`
	Checkout   string `json:"checkout"`
	DBPath     string `json:"db_path"`
}

type BlueprintPublishParams struct {
	Target      BlueprintTarget `json:"target"`
	Parent      *int64          `json:"parent"`
	Declaration string          `json:"declaration"`
}

type BlueprintPin struct {
	Target     BlueprintTarget `json:"target"`
	Revision   int64           `json:"revision"`
	Generation *int64          `json:"generation"`
}

type BlueprintInfo struct {
	Head        int64  `json:"head"`
	Revision    int64  `json:"revision"`
	Generation  int64  `json:"generation"`
	SpecHash    string `json:"spec_hash,omitempty"`
	Declaration string `json:"declaration,omitempty"`
}

type BlueprintPublished struct {
	Revision int64  `json:"revision"`
	SpecHash string `json:"spec_hash"`
}

func init() {
	Describe("blueprint.inspect", BlueprintTarget{}, BlueprintInfo{}, nil, nil)
	Describe("blueprint.publish", BlueprintPublishParams{}, BlueprintPublished{}, nil, nil)
	Describe("blueprint.bind", BlueprintPin{}, BlueprintInfo{}, nil, nil)
}
