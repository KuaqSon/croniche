(function () {
  "use strict";

  // Show times in the viewer's zone; the server sends UTC.
  function localize(root) {
    root.querySelectorAll("time[datetime]").forEach(function (el) {
      var d = new Date(el.getAttribute("datetime"));
      if (!isNaN(d)) el.textContent = d.toLocaleString();
    });
  }
  localize(document);

  // Refresh the schedule preview 300 ms after the schedule or time zone is typed.
  var preview = document.getElementById("preview");
  var sched = document.getElementById("schedule");
  var tz = document.getElementById("timezone");
  if (preview && sched && tz) {
    var timer, seq = 0;
    var refresh = function () {
      var mine = ++seq;
      var q = new URLSearchParams({ schedule: sched.value, timezone: tz.value });
      fetch("/schedule/preview?" + q, { credentials: "same-origin" })
        .then(function (r) { return r.ok && !r.redirected ? r.text() : null; })
        .then(function (html) {
          if (html === null || mine !== seq) return;
          preview.innerHTML = html; // a fragment the server has already escaped
          localize(preview);
        })
        .catch(function () {});
    };
    [sched, tz].forEach(function (el) {
      el.addEventListener("input", function () {
        clearTimeout(timer);
        timer = setTimeout(refresh, 300);
      });
    });
  }

  // The job form shows only the fieldset of the chosen type; without JS both show.
  var kinds = document.querySelectorAll("input[name=kind]");
  var showKind = function () {
    var on = document.querySelector("input[name=kind]:checked");
    document.querySelectorAll("fieldset[data-kind]").forEach(function (fs) {
      fs.hidden = !!on && fs.dataset.kind !== on.value;
    });
  };
  kinds.forEach(function (el) { el.addEventListener("change", showKind); });
  if (kinds.length) showKind();

  // Reload a page with data-refresh every that many seconds. A timer, unlike a
  // meta refresh, can be cancelled, so it cannot replace a form being sent.
  var reload, secs = Number(document.body.dataset.refresh);
  var arm = function () {
    if (secs > 0) reload = setTimeout(function () { location.reload(); }, secs * 1000);
  };
  arm();

  // Ask before a form with data-confirm is sent. Any submit stops the reload;
  // a cancelled one starts it again.
  document.addEventListener("submit", function (e) {
    clearTimeout(reload);
    var msg = e.target.dataset && e.target.dataset.confirm;
    if (msg && !confirm(msg)) {
      e.preventDefault();
      arm();
    }
  });

  // The jobs list renders a table and a card list with one checkbox per job each; keep the two in step.
  document.addEventListener("change", function (e) {
    var t = e.target;
    if (!t.matches("input[name=id]") || !t.form) return;
    t.form.querySelectorAll("input[name=id]").forEach(function (box) {
      if (box.value === t.value) box.checked = t.checked;
    });
  });

  // A [data-select-all] checkbox ticks every input[name=id] in its form.
  document.addEventListener("change", function (e) {
    if (!e.target.matches("[data-select-all]") || !e.target.form) return;
    e.target.form.querySelectorAll("input[name=id]").forEach(function (box) {
      box.checked = e.target.checked;
    });
  });
})();
