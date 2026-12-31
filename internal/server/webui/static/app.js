// PandaNexus 原生增强脚本（无框架、无构建链）：抽屉、二次确认、复制。
(function () {
  "use strict";

  function initDrawer() {
    var toggles = document.querySelectorAll("[data-drawer-toggle]");
    if (!toggles.length) return;
    var targetId = toggles[0].getAttribute("data-drawer-toggle") || "pnRack";
    var root = document.getElementById(targetId);
    if (!root) return;
    function setOpen(open) {
      root.classList.toggle("drawer-on", open);
      toggles.forEach(function (b) { b.setAttribute("aria-expanded", open ? "true" : "false"); });
    }
    toggles.forEach(function (b) {
      b.addEventListener("click", function (e) {
        e.stopPropagation();
        setOpen(!root.classList.contains("drawer-on"));
      });
    });
    document.addEventListener("click", function (e) {
      if (!root.classList.contains("drawer-on")) return;
      if (e.target.closest(".pn-side, .rack-side")) return;
      setOpen(false);
    });
    document.addEventListener("keydown", function (e) {
      if (e.key === "Escape") setOpen(false);
    });
  }

  function initConfirm() {
    document.querySelectorAll("form[data-confirm]").forEach(function (form) {
      form.addEventListener("submit", function (e) {
        var msg = form.getAttribute("data-confirm") || "确认执行该操作？";
        if (!window.confirm(msg)) e.preventDefault();
      });
    });
    document.querySelectorAll("button[data-confirm]").forEach(function (btn) {
      btn.addEventListener("click", function (e) {
        if (btn.form && btn.form.hasAttribute("data-confirm")) return;
        var msg = btn.getAttribute("data-confirm") || "确认执行该操作？";
        if (!window.confirm(msg)) e.preventDefault();
      });
    });
  }

  function initCopy() {
    document.querySelectorAll("[data-copy]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        var text = btn.getAttribute("data-copy") || "";
        if (!text) {
          var ref = btn.getAttribute("data-copy-ref");
          var el = ref ? document.querySelector(ref) : null;
          if (el) text = ("value" in el && el.value) ? el.value : (el.textContent || "");
        }
        if (!text) return;
        function done() {
          var old = btn.textContent;
          btn.textContent = "已复制";
          setTimeout(function () { btn.textContent = old; }, 1400);
        }
        if (navigator.clipboard && navigator.clipboard.writeText) {
          navigator.clipboard.writeText(text).then(done, function () { fallbackCopy(text, done); });
        } else {
          fallbackCopy(text, done);
        }
      });
    });
  }

  function fallbackCopy(text, cb) {
    var ta = document.createElement("textarea");
    ta.value = text;
    ta.style.position = "fixed";
    ta.style.left = "-9999px";
    document.body.appendChild(ta);
    ta.select();
    try { document.execCommand("copy"); cb(); } catch (e) {}
    document.body.removeChild(ta);
  }


  function initModal() {
    var dlgs = document.querySelectorAll("dialog.modal");
    if (!dlgs.length) return;
    function openDlg(d) {
      if (!d) return;
      if (typeof d.showModal === "function") {
        if (d.open) d.close();
        d.showModal();
      } else {
        d.setAttribute("open", "");
      }
      var input = d.querySelector("[data-modal-focus], input[type='text'], textarea");
      if (input) { try { input.focus(); } catch (e) {} }
    }
    function closeDlg(d) {
      if (!d) return;
      if (typeof d.close === "function" && d.open) d.close();
      else d.removeAttribute("open");
    }
    dlgs.forEach(function (d) {
      if (d.hasAttribute("open")) {
        // 服务端回显（如粘贴结果）时升级为真正的模态浮窗
        setTimeout(function () { openDlg(d); }, 0);
      }
      d.addEventListener("click", function (e) {
        if (e.target === d) closeDlg(d);
      });
    });
    document.addEventListener("click", function (e) {
      var opener = e.target.closest("[data-open-modal]");
      if (opener) {
        e.preventDefault();
        var id = opener.getAttribute("data-open-modal");
        openDlg(document.getElementById(id));
        return;
      }
      var closer = e.target.closest("[data-close-modal]");
      if (closer) {
        e.preventDefault();
        closeDlg(closer.closest("dialog.modal"));
      }
    });
  }

  document.addEventListener("DOMContentLoaded", function () {
    initDrawer();
    initConfirm();
    initCopy();
    initModal();
  });
})();
