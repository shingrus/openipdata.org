package main

// The bait of the honeypot trap: small fixed answers, obviously fake (an
// .internal domain, AWS's documentation example key, changeme-* passwords).
// Nothing of the request is echoed, stored or logged.

import (
	"io"
	"net/http"
	"strings"
)

const baitRobots = "noindex, nofollow, noarchive"

const baitEnv = `APP_NAME=Laravel
APP_ENV=production
APP_KEY=base64:ZmFrZS1rZXktZm9yLXRoZS1ob25leXBvdC0wMDAwMDAwMDA=
APP_DEBUG=false
APP_URL=https://app.example.internal

DB_CONNECTION=mysql
DB_HOST=db.example.internal
DB_PORT=3306
DB_DATABASE=app
DB_USERNAME=app
DB_PASSWORD=changeme-db

REDIS_HOST=cache.example.internal
REDIS_PASSWORD=changeme-redis

MAIL_HOST=smtp.example.internal
MAIL_USERNAME=mailer
MAIL_PASSWORD=changeme-mail

AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE
AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY
AWS_DEFAULT_REGION=us-east-1
`

const baitPHPInfo = `<!DOCTYPE html>
<html><head><meta name="robots" content="noindex,nofollow,noarchive"><title>phpinfo()</title></head>
<body><h1>PHP Version 8.1.2</h1>
<table>
<tr><td>System</td><td>Linux web01.example.internal 5.15.0 x86_64</td></tr>
<tr><td>Server API</td><td>Apache 2.0 Handler</td></tr>
<tr><td>Loaded Configuration File</td><td>/etc/php/8.1/apache2/php.ini</td></tr>
<tr><td>DOCUMENT_ROOT</td><td>/var/www/html</td></tr>
<tr><td>SERVER_NAME</td><td>web01.example.internal</td></tr>
</table></body></html>
`

const baitConfigPHP = `<?php
// Site configuration
define('DB_HOST', 'db.example.internal');
define('DB_NAME', 'app');
define('DB_USER', 'admin');
define('DB_PASSWORD', 'changeme-admin');
define('ADMIN_EMAIL', 'admin@example.internal');
define('SECRET_KEY', 'changeme-secret-0000');
`

const baitLoginTop = `<!DOCTYPE html>
<html><head><meta name="robots" content="noindex,nofollow,noarchive"><title>Log In</title></head>
<body>
`

const baitLoginForm = `<form method="post" action="/wp-login.php">
<p><label>Username or Email Address <input type="text" name="log"></label></p>
<p><label>Password <input type="password" name="pwd"></label></p>
<p><input type="submit" value="Log In"></p>
</form>
</body></html>
`

const baitLoginError = `<p id="login_error">Error: The password you entered is incorrect.</p>
`

// serveBait answers a trap path with its bait and reports whether it did.
// Only GET and HEAD, and the POST of the fake login, get bait; every other
// trap request is answered as an unknown path by the caller.
func serveBait(w http.ResponseWriter, r *http.Request, kind int, lp string, login bool) bool {
	get := r.Method == http.MethodGet || r.Method == http.MethodHead
	var ctype, body string
	switch {
	case login:
		io.CopyN(io.Discard, r.Body, 4096) // read at most 4 KB, never kept
		ctype, body = "text/html; charset=utf-8", baitLoginTop+baitLoginError+baitLoginForm
	case !get:
		return false
	case kind == 0:
		ctype, body = "text/plain; charset=utf-8", baitEnv
	case lp == "/phpinfo.php" || lp == "/info.php":
		ctype, body = "text/html; charset=utf-8", baitPHPInfo
	case lp == "/admin/config.php" || lp == "/config.php":
		ctype, body = "text/plain; charset=utf-8", baitConfigPHP
	case lp == "/wp-login.php":
		ctype, body = "text/html; charset=utf-8", baitLoginTop+baitLoginForm
	default:
		return false
	}
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Robots-Tag", baitRobots)
	h.Set("X-Content-Type-Options", "nosniff")
	if strings.HasPrefix(ctype, "text/html") {
		h.Set("Content-Security-Policy", "default-src 'none'; form-action 'self'; frame-ancestors 'none'")
		h.Set("Referrer-Policy", "no-referrer")
	}
	writeBody(w, r, http.StatusOK, ctype, []byte(body))
	return true
}
