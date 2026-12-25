package types

import "encoding/json"

// DefaultMaxSpaceBatchFiles is the per-request Space batch size assumed when a
// stored plan predates the max_space_batch_files field.
const DefaultMaxSpaceBatchFiles = 200

// DefaultMaxLinkDownloads caps a public link when its plan sets no cap of its
// own. A folder link gets this many downloads per file. No link is unlimited.
const DefaultMaxLinkDownloads = 20

// UnmarshalJSON defaults MaxSpaceBatchFiles for stored plan configs that were
// saved before the field existed (0 is a real value meaning unlimited).
func (p *PlanConfig) UnmarshalJSON(data []byte) error {
	type alias PlanConfig
	a := alias{MaxSpaceBatchFiles: DefaultMaxSpaceBatchFiles}
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*p = PlanConfig(a)
	return nil
}

// PlanConfigs wraps all plan configurations.
type PlanConfigs struct {
	Plans []PlanConfig `json:"plans"`
}
