// Hover cursor of the score history chart: a line at the nearest build and a box with its values.
(function () {
  var all = document.querySelectorAll(".chart");
  for (var i = 0; i < all.length; i++) init(all[i]);
  function init(c) {
    var d = c.querySelector(".chd"), pw = c.querySelector(".pw"), lg = c.querySelectorAll(".lg li"), p;
    if (!d || !pw) return;
    try { p = JSON.parse(d.textContent); } catch (e) { return; }
    if (!p.length) return;
    var ln = document.createElement("div"), bx = document.createElement("ul"), hd = document.createElement("li"), bs = [];
    ln.className = "cur";
    bx.className = "lg bx";
    bx.appendChild(hd);
    for (var j = 0; j < lg.length; j++) {
      var li = document.createElement("li"), b = document.createElement("b");
      li.appendChild(lg[j].firstChild.cloneNode(true));
      li.appendChild(document.createTextNode(lg[j].childNodes[1].nodeValue.trim()));
      li.appendChild(b);
      bx.appendChild(li);
      bs.push(b);
    }
    ln.style.display = bx.style.display = "none";
    pw.appendChild(ln);
    pw.appendChild(bx);
    function show(e) {
      var r = pw.getBoundingClientRect(), x = (e.clientX - r.left) / r.width * 1000, q = p[0], k;
      for (k = 1; k < p.length; k++) if (Math.abs(p[k][0] - x) < Math.abs(q[0] - x)) q = p[k];
      hd.textContent = q[1];
      for (k = 0; k < bs.length; k++) bs[k].textContent = q[k + 2] === null ? "—" : q[k + 2].toFixed(1) + "%";
      ln.style.left = q[0] / 10 + "%";
      ln.style.display = bx.style.display = "";
      var px = q[0] / 1000 * r.width, w = bx.offsetWidth, l = px + 12;
      if (l + w > r.width) l = px - 12 - w;
      bx.style.left = Math.max(0, Math.min(l, r.width - w)) + "px";
    }
    function hide() { ln.style.display = bx.style.display = "none"; }
    pw.addEventListener("pointermove", show);
    pw.addEventListener("pointerdown", show);
    pw.addEventListener("pointerleave", hide);
    pw.addEventListener("pointercancel", hide);
  }
})();
