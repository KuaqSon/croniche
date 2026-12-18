(function () {
  "use strict";

  // Show times in the viewer's zone; the server sends UTC.
  document.querySelectorAll("time[datetime]").forEach(function (el) {
    var d = new Date(el.getAttribute("datetime"));
    if (!isNaN(d)) el.textContent = d.toLocaleString();
  });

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
