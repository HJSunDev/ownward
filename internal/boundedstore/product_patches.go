package boundedstore

import (
	"context"
	"encoding/json"

	"github.com/HJSunDev/ownward/internal/contract"
)

// RuneInterval describes text actually submitted by this update, in the new revision.
type RuneInterval struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

type productOutcome struct {
	contract.MutationOutcome
	Submitted []RuneInterval `json:"submitted,omitempty"`
}

// Submitted intervals share the mutation receipt's publication and erasure lifetime.
func (s *Store) PatchReceiptRanges(ctx context.Context, op contract.OperationIdentity) ([]RuneInterval, error) {
	var ranges []RuneInterval
	err := s.view(ctx, func(q queryer) error {
		_, raw, found, e := lookupRawReceipt(ctx, q, op)
		if e != nil || !found {
			return e
		}
		var out []productOutcome
		if e = json.Unmarshal(raw, &out); e != nil {
			return e
		}
		if len(out) == 1 && !out[0].Purged {
			ranges = out[0].Submitted
		}
		return nil
	})
	return ranges, err
}
