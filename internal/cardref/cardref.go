// Package cardref names a board card the way every store and workflow does.
package cardref

// Ref names one card by workspace, board project, and item.
type Ref struct {
	Workspace string `json:"workspace"`
	Project   string `json:"project"`
	Item      string `json:"item"`
}

// Key is the deterministic card key and claim key.
func (r Ref) Key() string {
	return "card-" + r.Workspace + "-" + r.Project + "-" + r.Item
}

// IsZero reports whether the reference names no card.
func (r Ref) IsZero() bool {
	return r.Workspace == "" || r.Project == "" || r.Item == ""
}
