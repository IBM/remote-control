package session

import (
	"errors"
	"fmt"
)

// ErrSessionExists is returned by Store.Create when a session with the
// requested ID already exists. Creating over a live session would discard
// its approvals and output buffer, so duplicates are rejected instead.
var ErrSessionExists = errors.New("session already exists")

type notFoundError struct {
	id string
}

func (e *notFoundError) Error() string {
	return fmt.Sprintf("entry not found: %s", e.id)
}

func errNotFound(id string) error {
	return &notFoundError{id: id}
}

// IsNotFound reports whether err is a not-found error.
func IsNotFound(err error) bool {
	_, ok := err.(*notFoundError)
	return ok
}
