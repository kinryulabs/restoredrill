package source

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// WithoutPassword returns a restic repository address without the password in it. The
// user stays: with sftp, the same address can be another folder for another user.
func WithoutPassword(repo string) string {
	info := userinfo(repo)
	if user, _, found := strings.Cut(info, ":"); found {
		return strings.Replace(repo, "//"+info+"@", "//"+user+"@", 1)
	}
	return repo
}

// userinfo returns the user:password part of an address, exactly as it is written.
func userinfo(repo string) string {
	start := strings.Index(repo, "//")
	if start < 0 {
		return ""
	}
	rest := repo[start+2:]
	if u, err := url.Parse("x://" + rest); err == nil {
		if u.User == nil {
			return ""
		}
		if end := strings.IndexAny(rest, "/?#"); end >= 0 {
			rest = rest[:end]
		}
	}
	// In an address that does not parse, the password can hold any character.
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		return rest[:at]
	}
	return ""
}

// addressSecrets lists the forms in which an address's credentials can turn up in an error.
func addressSecrets(repo string) []string {
	info := userinfo(repo)
	if info == "" {
		// A password starting with digits and a slash parses as a port and a path.
		if start := strings.Index(repo, "//"); start >= 0 {
			if at := strings.LastIndex(repo[start:], "@"); at > 2 {
				return []string{repo[start+2 : start+at]}
			}
		}
		return nil
	}
	_, password, _ := strings.Cut(info, ":")
	out := []string{info, password}
	if plain, err := url.PathUnescape(password); err == nil {
		out = append(out, plain, url.UserPassword("", plain).String()[1:])
	}
	for _, s := range out {
		out = append(out, strings.Trim(strconv.Quote(s), `"`))
	}
	return out
}

// quotedAddress matches the address in "parse" errors. Go may have cut it, so that
// looking for the whole password finds nothing.
var quotedAddress = regexp.MustCompile(`parse "(?:[^"\\]|\\.)*"`)

// quotedPiece matches Go's address errors, which quote the part they stumble over.
var quotedPiece = regexp.MustCompile(`(invalid (?:URL escape|port|character)) "(?:[^"\\]|\\.)*"`)
