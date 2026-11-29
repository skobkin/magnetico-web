/* Remembers whether a <details data-remember="..."> is open, per browser. A convenience
   only: every access to storage is guarded and the page works without it. */
(function () {
  "use strict";
  var prefix = "magnetico-open:";
  Array.prototype.forEach.call(document.querySelectorAll("details[data-remember]"), function (d) {
    var key = prefix + d.getAttribute("data-remember");
    try {
      var v = localStorage.getItem(key);
      if (v === "0") d.open = false;
      else if (v === "1") d.open = true;
    } catch (e) { /* storage unavailable: keep the default */ }
    d.addEventListener("toggle", function () {
      try { localStorage.setItem(key, d.open ? "1" : "0"); } catch (e) { /* ignore */ }
    });
  });
})();
