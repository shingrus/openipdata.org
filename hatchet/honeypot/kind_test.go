package honeypot

import "testing"

// The same table of example paths as the website's trap test (hpSamples), with the kind names.
func TestPathKind(t *testing.T) {
	samples := map[string][]string{
		"env":       {"/.env", "/.env.production", "/app/.env", "/.ENV"},
		"vcs":       {"/.git", "/.git/config", "/.svn/entries", "/.hg/store", "/.DS_Store"},
		"secrets":   {"/.aws/credentials", "/.ssh/id_rsa", "/.docker/config.json", "/.vscode/sftp.json", "/.idea/workspace.xml", "/config.json", "/config.yml", "/config.yaml", "/docker-compose.yml", "/credentials"},
		"wordpress": {"/wp-login.php", "/wp-admin/", "/wp-content/x", "/wordpress/", "/xmlrpc.php"},
		"php":       {"/phpinfo.php", "/info.php", "/config.php", "/admin/config.php", "/x.phtml", "/a.asp", "/a.aspx", "/a.jsp", "/a.cgi"},
		"admin":     {"/phpmyadmin/", "/pma/", "/myadmin", "/adminer.php.x", "/administrator/", "/manager/html", "/jenkins/", "/console", "/solr/"},
		"backup":    {"/db.sql", "/site.bak", "/index.old", "/.x.swp", "/www.zip", "/a.tar", "/a.tgz"},
		"devices":   {"/cgi-bin/luci", "/boaform/admin/formLogin", "/HNAP1/", "/actuator/env", "/server-status", "/owa/auth", "/autodiscover/autodiscover.xml", "/remote/login", "/global-protect/login.esp", "/vendor/phpunit/x"},
	}
	for want, paths := range samples {
		for _, p := range paths {
			if got := pathKind(p); got != want {
				t.Errorf("%s: kind %q, want %q", p, got, want)
			}
		}
	}
	for _, p := range []string{"/", "/envelope", "/as15169", "/wpa", "/config", "/pmx", "/blog/x"} {
		if k := pathKind(p); k != "" {
			t.Errorf("%s: kind %q, want none", p, k)
		}
	}
}
