package control

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

var uriDatabase = regexp.MustCompile(`^/[a-zA-Z0-9_-]{1,63}$`)

// DefaultDatabase holds the data when the MongoDB URI names no database.
const DefaultDatabase = "c4a"

// DatabaseName returns the database a MongoDB URI (mongodb:// or
// mongodb+srv://) names in its path, or DefaultDatabase without one.
func DatabaseName(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "mongodb" && u.Scheme != "mongodb+srv") || u.Host == "" {
		return "", errors.New("unsupported MongoDB URI")
	}
	if u.Path == "" || u.Path == "/" {
		return DefaultDatabase, nil
	}
	if !uriDatabase.MatchString(u.Path) {
		return "", errors.New("invalid MongoDB database name")
	}
	return strings.TrimPrefix(u.Path, "/"), nil
}
