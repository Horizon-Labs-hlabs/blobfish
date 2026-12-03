// blobfish UI helpers – no inline scripts (strict CSP), no third-party code.
(function () {
  "use strict";

  // Confirmation dialogs for destructive forms.
  document.addEventListener("submit", function (ev) {
    var f = ev.target;
    var btn = ev.submitter;
    var msg = (btn && btn.getAttribute("data-confirm")) || f.getAttribute("data-confirm");
    if (msg && !window.confirm(msg)) {
      ev.preventDefault();
    }
  });

  // Forms that save immediately when a checkbox changes (the submit button is only a no-JS fallback).
  document.querySelectorAll("form[data-autosubmit]").forEach(function (f) {
    f.querySelectorAll("[data-autosubmit-fallback]").forEach(function (b) { b.hidden = true; });
    f.addEventListener("change", function () { f.requestSubmit(); });
  });

  // "select all" checkboxes.
  document.querySelectorAll("[data-select-all]").forEach(function (box) {
    box.addEventListener("change", function () {
      var name = box.getAttribute("data-select-all");
      box.closest("form").querySelectorAll('input[type=checkbox][name="' + name + '"]').forEach(function (c) {
        c.checked = box.checked;
      });
    });
  });

  // Live progress polling (server renders an escaped HTML fragment).
  document.querySelectorAll("[data-poll]").forEach(function (el) {
    var url = el.getAttribute("data-poll");
    var timer = setInterval(function () {
      fetch(url, { credentials: "same-origin", headers: { "Accept": "text/html" } })
        .then(function (r) {
          if (r.redirected || !r.ok) { clearInterval(timer); return null; }
          var finished = r.headers.get("X-Run-Finished") === "1";
          return r.text().then(function (t) { return { t: t, finished: finished }; });
        })
        .then(function (res) {
          if (!res) { return; }
          if (res.finished) { clearInterval(timer); window.location.reload(); return; }
          el.innerHTML = res.t;
        })
        .catch(function () { clearInterval(timer); });
    }, 2000);
  });

  // Repository form: show fields depending on kind/action.
  var rf = document.querySelector("[data-repo-form]");
  if (rf) {
    var update = function () {
      var kind = (rf.querySelector('input[name=kind]:checked') || {}).value;
      var action = (rf.querySelector('input[name=action]:checked') || {}).value;
      rf.querySelectorAll("[data-show-kind]").forEach(function (e) {
        e.hidden = e.getAttribute("data-show-kind") !== kind;
      });
      rf.querySelectorAll("[data-show-action]").forEach(function (e) {
        e.hidden = e.getAttribute("data-show-action") !== action;
      });
    };
    rf.addEventListener("change", update);
    update();
  }
})();
