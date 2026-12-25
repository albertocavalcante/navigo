package cdp

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ErrStaleReference is matched by errors.Is when the node, object or execution
// context a command referred to is gone, usually because a navigation or reload
// replaced the document. It does not cover every outdated reference, and the
// command may already have had effects.
var ErrStaleReference = errors.New("stale reference")

// staleReferenceMessages are what Chrome says about a gone reference. Their
// code, -32000, is shared with other failures, so only the text tells them apart.
var staleReferenceMessages = []string{
	"Could not find node with given id",
	"No node with given id found",
	"No node found for given backend id",
	"Node with given id does not belong to the document",
	"Cannot find context with specified id",
	"Could not find object with given id",
	"Execution context was destroyed",
	"Inspected target navigated or closed",
}

type Error struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}

	return fmt.Sprintf("cdp error %d: %s", e.Code, e.Message)
}

// Is reports whether e is the kind of failure that target names.
func (e *Error) Is(target error) bool {
	if e == nil || target != ErrStaleReference || e.Code != -32000 {
		return false
	}

	return slices.ContainsFunc(staleReferenceMessages, func(message string) bool {
		return strings.Contains(e.Message, message)
	})
}

// ErrSessionDetached is matched by errors.Is when a command cannot be answered
// because its session was detached from the target.
var ErrSessionDetached = errors.New("cdp session detached")
