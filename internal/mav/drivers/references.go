package drivers

import (
	"context"
	"encoding/json"
	"strings"
)

// ReferenceDriver is an optional observation/checked-input protocol. It is
// separate from an autonomous agent: callers still own planning and success.
type ReferenceDriver interface {
	Driver
	ReferenceSnapshot(context.Context, Target) (ReferenceSnapshot, error)
	ExecuteReference(context.Context, Target, ReferenceSnapshot, ReferenceOperation) (ReferenceResult, error)
}

// ReferenceTreeDriver obtains the semantic tree and its opaque references in
// one observation, for drivers whose next tree read invalidates every token.
type ReferenceTreeDriver interface {
	ReferenceDriver
	ReferenceTree(context.Context, Target) (TreeResult, ReferenceSnapshot, error)
}

// WebReferenceDriver also lists the controls of web content rendered out of
// process (WKWebView pages, Safari, SFSafariViewController and
// ASWebAuthenticationSession sheets), which the accessibility tree does not
// carry. Its web elements are refs that ExecuteReference acts on.
type WebReferenceDriver interface {
	ReferenceDriver
	WebReferenceSnapshot(context.Context, Target) (ReferenceSnapshot, error)
}

// IsWebReference reports whether a ref names a web control ("w3") rather than
// an element of the accessibility tree ("e12").
func IsWebReference(ref string) bool {
	return len(ref) > 1 && ref[0] == 'w' && strings.Trim(ref[1:], "0123456789") == ""
}

type ReferenceElement struct{ Ref, Action, Role, Label, Value, ID, Frame string }
type ReferenceSnapshot struct {
	ID       string
	PID      int
	Context  json.RawMessage
	Elements []ReferenceElement
	// WebControls is how many web controls the capture found; zero when the
	// capture did not ask for web content.
	WebControls int
}
type ReferenceOperation struct{ Kind, Ref, Text, Direction string }
type ReferenceResult struct {
	Delivery string // not_sent, completed, partial, unknown
	Stale    bool
	Receipt  *InputReceipt
	Raw      json.RawMessage
}
