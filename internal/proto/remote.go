package proto

import "strings"

// NormalizeRemote turns a git remote URL into the host/path key used to match projects:
// git@github.com:u/r.git, https://user:pw@GitHub.com/u/r/, ssh://git@github.com:22/u/r.git
// -> github.com/u/r. The CLI and the daemon must both use this so keys match.
func NormalizeRemote(u string) string {
	u = strings.TrimSpace(u)
	if u == "" {
		return ""
	}
	scheme := false
	if i := strings.Index(u, "://"); i >= 0 {
		u, scheme = u[i+3:], true
	}
	if i := strings.Index(u, "@"); i >= 0 && i < strings.Index(u+"/", "/") {
		u = u[i+1:]
	}
	if scheme {
		// drop :port
		if i := strings.Index(u, "/"); i > 0 {
			if j := strings.Index(u[:i], ":"); j >= 0 {
				u = u[:j] + u[i:]
			}
		}
	} else if i := strings.Index(u, ":"); i >= 0 && !strings.Contains(u[:i], "/") {
		// scp-like host:path
		u = u[:i] + "/" + strings.TrimLeft(u[i+1:], "/")
	}
	u = strings.TrimSuffix(strings.TrimRight(u, "/"), ".git")
	if i := strings.Index(u, "/"); i >= 0 {
		u = strings.ToLower(u[:i]) + u[i:]
	}
	return u
}

// HTTPSOrigin turns a git remote URL into an https clone URL the board can use with its
// stored credentials: git@github.com:u/r.git and ssh://git@host/u/r become
// https://host/u/r.git. http(s) URLs are kept (userinfo stripped, so no token leaks).
// Local paths, file:// URLs and anything unparseable return "" (local-only project).
func HTTPSOrigin(u string) string {
	u = strings.TrimSpace(u)
	if u == "" || strings.HasPrefix(u, "file://") || strings.HasPrefix(u, "/") || strings.HasPrefix(u, ".") {
		return ""
	}
	var host, path string
	if i := strings.Index(u, "://"); i >= 0 {
		scheme := strings.ToLower(u[:i])
		rest := u[i+3:]
		if scheme != "https" && scheme != "http" && scheme != "ssh" && scheme != "git" {
			return ""
		}
		if j := strings.Index(rest, "/"); j > 0 {
			host, path = rest[:j], rest[j+1:]
		} else {
			return ""
		}
		if k := strings.LastIndex(host, "@"); k >= 0 {
			host = host[k+1:]
		}
		if scheme != "http" && scheme != "https" { // ssh/git ports are a different service
			if k := strings.Index(host, ":"); k >= 0 {
				host = host[:k]
			}
			scheme = "https"
		}
		path = strings.TrimLeft(path, "/")
		if host == "" || path == "" {
			return ""
		}
		if !strings.HasSuffix(path, ".git") {
			path += ".git"
		}
		return scheme + "://" + host + "/" + path
	}
	// scp-like: [user@]host:path
	i := strings.Index(u, ":")
	if i <= 0 || strings.Contains(u[:i], "/") {
		return ""
	}
	host, path = u[:i], strings.TrimLeft(u[i+1:], "/")
	if k := strings.LastIndex(host, "@"); k >= 0 {
		host = host[k+1:]
	}
	if host == "" || path == "" {
		return ""
	}
	if !strings.HasSuffix(path, ".git") {
		path += ".git"
	}
	return "https://" + host + "/" + path
}
