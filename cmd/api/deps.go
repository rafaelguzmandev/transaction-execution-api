package main

import (
	"time"

	"github.com/google/uuid"
)

// systemClock is the production application.Clock.
type systemClock struct{}

// Now returns the current time in UTC.
func (systemClock) Now() time.Time {
	return time.Now().UTC() //nolint:forbidigo // the Clock implementation is the one place allowed to read the wall clock.
}

// uuidV7Generator is the production application.IDGenerator. UUIDv7 is
// time-ordered, which keeps inserts local in the primary key index.
type uuidV7Generator struct{}

// NewID returns a new UUIDv7. uuid.NewV7 only fails if crypto/rand does,
// and since Go 1.24 crypto/rand never returns an error (it aborts the
// program instead), so Must cannot panic here.
func (uuidV7Generator) NewID() string {
	return uuid.Must(uuid.NewV7()).String()
}
