package models

// Action is what happened to an address on the watched interface.
type Action int

const (
	// Upsert means the address was added (or already present at startup).
	Upsert Action = iota
	// Delete means the address was removed.
	Delete
)

func (a Action) String() string {
	if a == Delete {
		return "delete"
	}
	return "upsert"
}
