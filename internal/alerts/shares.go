// SPDX-License-Identifier: AGPL-3.0-or-later

package alerts

// ShareInput is a share Samba does not serve, and its pool (R26).
type ShareInput struct {
	Share string
	Pool  string
}

// EvaluateShares raises a warning for each share smb.conf left out: its pool
// is not mounted while its folder exists anyway (on the SD card), or another
// file system is mounted in the pool's place. It ends once the share is
// served again (the scheduler applies smb.conf when the mount changes).
func EvaluateShares(withheld []ShareInput) []Condition {
	out := make([]Condition, 0, len(withheld))
	for _, w := range withheld {
		out = append(out, Condition{ID: "share.withheld:" + w.Share, Level: Warn, Code: "share.withheld",
			Params: map[string]any{"share": w.Share, "pool": w.Pool}})
	}
	return out
}
