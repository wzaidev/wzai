package core

// AccessHook is a manifest-declared pre-dispatch gate: when the event matches
// either the text pattern (match) or the route (event), access-control rules
// for this hook id are evaluated; a block drops the event for that plugin.
type AccessHook struct {
	ID          string `json:"id" yaml:"id"`
	Match       string `json:"match,omitempty" yaml:"match,omitempty"`
	Event       string `json:"event,omitempty" yaml:"event,omitempty"`
	Description string `json:"description,omitempty" yaml:"description,omitempty"`
}
