// The browser's position for the location reports: sent to POST /fix/location on a click; with the permission already given, at once and without a button.
(function () {
  var b = document.getElementById("geo"), n = document.getElementById("geo-n");
  if (!b || !navigator.geolocation) return;
  // Read the position and send it (the server rounds it, keeps no address); ok after a 204, bad after anything else.
  function go(ok, bad) {
    navigator.geolocation.getCurrentPosition(function (p) {
      var c = p.coords, k = new AbortController();
      setTimeout(function () { k.abort(); }, 10000);
      fetch("/fix/location", { method: "POST", signal: k.signal, headers: { "X-Fix": "1", "Content-Type": "application/x-www-form-urlencoded" },
        body: "lat=" + c.latitude + "&lon=" + c.longitude + "&acc=" + c.accuracy })
        .then(function (r) { r.status == 204 ? ok() : bad(); }, bad);
    }, bad, { enableHighAccuracy: false, timeout: 10000, maximumAge: 600000 });
  }
  // The permission is not given yet: the button appears, and only its click can bring up the browser's own question.
  // The note says what is kept: next to the button, and after a silent send.
  function note() { if (n) n.hidden = false; }
  function show() {
    b.hidden = false;
    note();
    b.onclick = function () {
      b.disabled = true;
      go(function () { b.textContent = "Thanks"; }, function () { b.disabled = false; });
    };
  }
  if (!navigator.permissions) return show();
  navigator.permissions.query({ name: "geolocation" }).then(function (s) {
    if (s.state == "granted") go(note, function () {});
    else if (s.state == "prompt") show();
  }, show);
})();
