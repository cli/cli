package git

import (
	"net/url"
	"strings"
)

func IsURL(u string) bool {
	return strings.HasPrefix(u, "git@") || isSupportedProtocol(u)
}

func isSupportedProtocol(u string) bool {
	lower := strings.ToLower(u)
	return strings.HasPrefix(lower, "ssh:") ||
		strings.HasPrefix(lower, "git+ssh:") ||
		strings.HasPrefix(lower, "git:") ||
		strings.HasPrefix(lower, "http:") ||
		strings.HasPrefix(lower, "git+https:") ||
		strings.HasPrefix(lower, "https:")
}

func isPossibleProtocol(u string) bool {
	lower := strings.ToLower(u)
	return isSupportedProtocol(u) ||
		strings.HasPrefix(lower, "ftp:") ||
		strings.HasPrefix(lower, "ftps:") ||
		strings.HasPrefix(lower, "file:")
}

// ParseURL normalizes git remote urls
func ParseURL(rawURL string) (*url.URL, error) {
	if !isPossibleProtocol(rawURL) &&
		strings.ContainsRune(rawURL, ':') &&
		// not a Windows path
		!strings.ContainsRune(rawURL, '\\') {
		// support scp-like syntax for ssh protocol
		rawURL = "ssh://" + strings.Replace(rawURL, ":", "/", 1)
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}

	switch u.Scheme {
	case "git+https":
		u.Scheme = "https"
	case "git+ssh":
		u.Scheme = "ssh"
	}

	if u.Scheme != "ssh" {
		return u, nil
	}

	if strings.HasPrefix(u.Path, "//") {
		u.Path = strings.TrimPrefix(u.Path, "/")
	}

	u.Host = strings.TrimSuffix(u.Host, ":"+u.Port())

	return u, nil
}
