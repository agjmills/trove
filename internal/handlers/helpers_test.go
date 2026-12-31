package handlers

import (
	"crypto/rand"
	"strconv"
)

// generateToken returns a token for a share link that a test creates directly in
// the database.
func generateToken() (string, error) {
	return rand.Text(), nil
}

func itoa(i int) string { return strconv.Itoa(i) }
