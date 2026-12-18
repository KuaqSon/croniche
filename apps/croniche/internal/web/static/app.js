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

  // Ask before a form with data-confirm is sent.
  document.addEventListener("submit", function (e) {
    var msg = e.target.dataset && e.target.dataset.confirm;
    if (msg && !confirm(msg)) e.preventDefault();
  });

  // A [data-select-all] checkbox ticks every input[name=id] in its form.
  document.addEventListener("change", function (e) {
    if (!e.target.matches("[data-select-all]") || !e.target.form) return;
    e.target.form.querySelectorAll("input[name=id]").forEach(function (box) {
      box.checked = e.target.checked;
    });
  });
})();
