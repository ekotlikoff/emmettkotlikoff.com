(function () {
  var params = new URLSearchParams(window.location.search);
  var table = params.get("table");
  if (table) {
    var frame = document.getElementById("poker-frame");
    if (frame) {
      frame.src = "/poker/?table=" + encodeURIComponent(table);
    }
  }
})();
