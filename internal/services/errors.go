// Package services holds Trove's business logic, independent of HTTP. Web
// handlers, and any future API, call it with plain values and turn the results
// into responses.
package services

import (
	"errors"

	"gorm.io/gorm"
)

// Kind classifies an Error, so that callers can choose how to respond.
type Kind int

const (
	KindInternal Kind = iota
	KindInvalid
	KindUnauthorized
	KindForbidden
	KindNotFound
	KindConflict
	KindGone
	KindTooLarge
	KindQuotaExceeded
)

// Error is a failure with a message that is safe to show to users. Any other
// error returned by a service is unexpected and must not be shown.
type Error struct {
	Kind    Kind
	Message string
	Err     error // underlying cause, for logging (optional)
}

func (e *Error) Error() string {
	if e.Err != nil {
		return e.Message + ": " + e.Err.Error()
	}
	return e.Message
}

func (e *Error) Unwrap() error { return e.Err }

// KindOf returns the kind of err, or KindInternal if it is not an Error.
func KindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return KindInternal
}

var (
	// ErrQuotaExceeded means that a file does not fit in the user's quota.
	ErrQuotaExceeded = newError(KindQuotaExceeded, "Storage quota exceeded")

	// ErrUnchanged means that a rename or move has nothing to do.
	ErrUnchanged = errors.New("nothing to change")
)

func newError(kind Kind, message string) *Error {
	return &Error{Kind: kind, Message: message}
}

// first loads the first match of query into dest. If there is none it returns a
// KindNotFound error with the given message.
func first(query *gorm.DB, dest any, notFound string) error {
	err := query.First(dest).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return newError(KindNotFound, notFound)
	}
	return err
}
