package honeypot

import "strings"

// pathKind is the kind of trap path of a request path, "" for any other path. It reproduces the
// rules of the website's trap (hpKind) exactly, in the same order; the first match wins. The
// website's test table is pinned in TestPathKind. The kind "login" (a POST to the WordPress
// login) is never a path kind.
func pathKind(path string) string {
	p := strings.ToLower(path)
	switch {
	case strings.HasSuffix(p, ".env") || strings.HasPrefix(p, "/.env"):
		return "env"
	case p == "/.git" || p == "/.ds_store" || hasAnyPrefix(p, "/.git/", "/.svn/", "/.hg/"):
		return "vcs"
	case p == "/config.json" || p == "/config.yml" || p == "/config.yaml" || p == "/docker-compose.yml" || p == "/credentials" ||
		hasAnyPrefix(p, "/.aws/", "/.ssh/", "/.docker/", "/.vscode/", "/.idea/"):
		return "secrets"
	case p == "/xmlrpc.php" || hasAnyPrefix(p, "/wp-", "/wordpress"):
		return "wordpress"
	case hasAnySuffix(p, ".php", ".phtml", ".asp", ".aspx", ".jsp", ".cgi"):
		return "php"
	case hasAnyPrefix(p, "/phpmyadmin", "/pma", "/myadmin", "/adminer", "/administrator", "/manager/html", "/jenkins", "/console", "/solr"):
		return "admin"
	case hasAnySuffix(p, ".sql", ".bak", ".old", ".swp", ".zip", ".tar", ".tgz"):
		return "backup"
	case hasAnyPrefix(p, "/cgi-bin/", "/boaform/", "/hnap1", "/actuator", "/server-status", "/owa/", "/autodiscover/", "/remote/login", "/global-protect/", "/vendor/phpunit/"):
		return "devices"
	}
	return ""
}

func hasAnyPrefix(p string, l ...string) bool {
	for _, x := range l {
		if strings.HasPrefix(p, x) {
			return true
		}
	}
	return false
}

func hasAnySuffix(p string, l ...string) bool {
	for _, x := range l {
		if strings.HasSuffix(p, x) {
			return true
		}
	}
	return false
}
