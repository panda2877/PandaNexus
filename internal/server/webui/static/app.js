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


  function ensureTopProgress() {
    var bar = document.getElementById("pn-top-progress");
    if (!bar) {
      bar = document.createElement("div");
      bar.id = "pn-top-progress";
      bar.setAttribute("aria-hidden", "true");
      document.body.appendChild(bar);
    }
    return bar;
  }

  function initBusyForms() {
    var activeTimers = [];
    function resetAll() {
      activeTimers.forEach(function (t) { clearInterval(t); });
      activeTimers = [];
      document.querySelectorAll("form[data-busy-active='1']").forEach(function (f) {
        f.removeAttribute("data-busy-active");
      });
      document.querySelectorAll(".is-busy").forEach(function (b) {
        if (b.getAttribute("data-orig-label")) b.textContent = b.getAttribute("data-orig-label");
        b.classList.remove("is-busy");
        b.removeAttribute("aria-disabled");
      });
      document.querySelectorAll("[data-busy-shown='1']").forEach(function (p) {
        p.hidden = true;
        p.removeAttribute("data-busy-shown");
      });
      document.querySelectorAll(".busy-dim").forEach(function (el) { el.classList.remove("busy-dim"); });
      var bar = document.getElementById("pn-top-progress");
      if (bar) bar.classList.remove("on");
    }

    document.addEventListener("submit", function (e) {
      if (e.defaultPrevented) return;
      var form = e.target;
      if (!form || !form.hasAttribute("data-busy")) return;
      if (form.getAttribute("data-busy-active") === "1") {
        e.preventDefault();
        return;
      }
      form.setAttribute("data-busy-active", "1");
      ensureTopProgress().classList.add("on");

      var btn = e.submitter || form.querySelector("button[type='submit'], button:not([type])");
      if (btn) {
        btn.setAttribute("data-orig-label", btn.textContent || "");
        btn.classList.add("is-busy");
        btn.setAttribute("aria-disabled", "true");
        // 不设置 disabled 属性，避免浏览器提交时丢掉按钮的 name/value；用 aria-disabled + pointer-events 阻止重复点击
        btn.textContent = form.getAttribute("data-busy") || "处理中…";
      }

      var sel = form.getAttribute("data-busy-panel");
      if (sel) {
        var panel = document.querySelector(sel);
        if (panel) {
          panel.hidden = false;
          panel.setAttribute("data-busy-shown", "1");
          var timerEl = panel.querySelector("[data-busy-elapsed]");
          if (timerEl) {
            var t0 = Date.now();
            timerEl.textContent = "0.0";
            var tm = setInterval(function () {
              timerEl.textContent = ((Date.now() - t0) / 1000).toFixed(1);
            }, 100);
            activeTimers.push(tm);
          }
        }
      }
      var dimSel = form.getAttribute("data-busy-dim");
      if (dimSel) {
        var dimEl = document.querySelector(dimSel);
        if (dimEl) dimEl.classList.add("busy-dim");
      }
    });

    window.addEventListener("pageshow", resetAll);
  }

  function initResultFilter() {
    var bar = document.querySelector("[data-result-filter]");
    if (!bar) return;
    var rows = Array.prototype.slice.call(document.querySelectorAll("[data-rrow]"));
    if (!rows.length) return;
    var groups = Array.prototype.slice.call(document.querySelectorAll("[data-hit-group]"));
    var keyword = (bar.getAttribute("data-keyword") || "").toLowerCase();

    function ctrl(name) { return bar.querySelector("[data-f='" + name + "']"); }
    function val(name) { var c = ctrl(name); return c && typeof c.value === "string" ? c.value.trim() : ""; }

    function apply() {
      var q = val("q").toLowerCase();
      var pan = val("pan").toLowerCase();
      var quality = val("quality").toLowerCase();
      var inlib = val("inlib");
      var landing = val("landing");
      var exBox = ctrl("exact");
      var exactOn = !!(exBox && exBox.checked);
      var isFiltering = !!(q || pan || quality || inlib || landing || exactOn);
      var shown = 0;

      groups.forEach(function (g) {
        var gRows = Array.prototype.slice.call(g.querySelectorAll("[data-rrow]"));
        var expanded = g.getAttribute("data-expanded") === "1";
        var visCount = 0;
        gRows.forEach(function (r) {
          var ok = true;
          var t = (r.getAttribute("data-title") || "").toLowerCase();
          var rp = (r.getAttribute("data-pan") || "").toLowerCase();
          var rq = (r.getAttribute("data-quality") || "").toLowerCase();
          var ri = r.getAttribute("data-inlib") || "";
          var rl = r.getAttribute("data-landing") || "";
          if (q && t.indexOf(q) < 0) ok = false;
          if (ok && exactOn && keyword && t.indexOf(keyword) < 0) ok = false;
          if (ok && pan) {
            if (pan === "bt") ok = (rp === "magnet" || rp === "torrent");
            else ok = rp === pan;
          }
          if (ok && quality) {
            if (quality === "4k") ok = (rq.indexOf("4k") >= 0 || rq.indexOf("2160") >= 0);
            else ok = rq.indexOf(quality) >= 0;
          }
          if (ok && inlib && ri !== inlib) ok = false;
          if (ok && landing && rl !== landing) ok = false;
          // 未开启筛选时受「每组前 10 条预览」限制；筛选开启时展示全部匹配项
          var isExtra = r.getAttribute("data-extra") === "1";
          if (ok && isExtra && !isFiltering && !expanded) ok = false;
          r.hidden = !ok;
          r.style.display = ok ? "" : "none";
          if (ok) visCount++;
        });

        g.hidden = (visCount === 0 && gRows.length > 0);
        g.style.display = g.hidden ? "none" : "";
        var cnt = g.querySelector("[data-group-count]");
        if (cnt) {
          if (isFiltering) cnt.textContent = "显示 " + visCount + " / " + gRows.length + " 条";
          else if (gRows.length > 10 && !expanded) cnt.textContent = "前 " + visCount + " / 共 " + gRows.length + " 条";
          else cnt.textContent = gRows.length + " 条";
        }
        var moreBtn = g.querySelector("[data-expand-more]");
        if (moreBtn) {
          moreBtn.hidden = isFiltering;
          moreBtn.textContent = expanded ? ("收起为前 10 条 ▴") : ("展开全部 " + gRows.length + " 条 ▾");
        }
        var chip = document.querySelector("[data-chip-for='#" + g.id + "']");
        if (chip) chip.hidden = (visCount === 0);
        shown += visCount;
      });

      var counter = document.querySelector("[data-filter-count]");
      var anyBig = groups.some(function (g) { return g.querySelectorAll("[data-rrow]").length > 10; });
      if (counter) counter.textContent = isFiltering ? ("显示 " + shown + " / 共 " + rows.length + " 条") : ("共 " + rows.length + " 条" + (anyBig ? "（每组前 10 条预览）" : ""));
      var emptyBox = document.querySelector("[data-filter-empty]");
      if (emptyBox) emptyBox.hidden = !(isFiltering && shown === 0);
    }

    bar.addEventListener("input", function (e) { if (e.target.hasAttribute("data-f")) apply(); });
    bar.addEventListener("change", function (e) { if (e.target.hasAttribute("data-f")) apply(); });
    document.addEventListener("click", function (e) {
      var more = e.target.closest("[data-expand-more]");
      if (more) {
        e.preventDefault();
        var grp = more.closest("[data-hit-group]");
        if (grp) {
          if (grp.getAttribute("data-expanded") === "1") grp.removeAttribute("data-expanded");
          else grp.setAttribute("data-expanded", "1");
          apply();
        }
        return;
      }
      var rst = e.target.closest("[data-f-reset]");
      if (!rst) return;
      e.preventDefault();
      bar.querySelectorAll("[data-f]").forEach(function (c) {
        if (c.type === "checkbox") c.checked = false;
        else c.value = "";
        if (c.tagName === "SELECT") c.selectedIndex = 0;
      });
      groups.forEach(function (g) { g.removeAttribute("data-expanded"); });
      apply();
    });

    apply();
  }


  function initLinkJobCard() {
    var card = document.querySelector("[data-job-card]");
    if (!card || card.getAttribute("data-job-status") !== "running") return;
    var id = card.getAttribute("data-job-card");
    function setField(name, val) {
      var el = card.querySelector("[data-job-field='" + name + "']");
      if (el && val !== undefined) el.textContent = String(val);
    }
    function renderLogs(list) {
      var tb = card.querySelector("[data-job-logs]");
      if (!tb || !Array.isArray(list)) return;
      tb.textContent = "";
      list.slice(0, 30).forEach(function (it) {
        var tr = document.createElement("tr");
        var tdT = document.createElement("td"); tdT.className = "u-name"; tdT.textContent = it.title || "";
        var tdS = document.createElement("td");
        var badge = document.createElement("span"); badge.className = it.ok ? "tl tl-ok" : "tl tl-crit";
        badge.textContent = it.ok ? "通过" : "未过";
        tdS.appendChild(badge);
        var tdD = document.createElement("td"); tdD.className = "sub"; tdD.textContent = it.detail || "";
        tr.appendChild(tdT); tr.appendChild(tdS); tr.appendChild(tdD);
        tb.appendChild(tr);
      });
      var tbl = tb.closest("table");
      if (tbl) tbl.style.display = list.length ? "" : "none";
    }
    var timer = setInterval(function () {
      fetch("/api/v1/library/jobs/" + encodeURIComponent(id), { credentials: "same-origin" })
        .then(function (r) { return r.ok ? r.json() : null; })
        .then(function (j) {
          if (!j) return;
          setField("done", j.done); setField("ok", j.ok); setField("failed", j.failed);
          setField("written", j.written); setField("percent", j.percent);
          setField("current", j.current || "—"); setField("summary", j.summary || "");
          var bar = card.querySelector("[data-job-bar]");
          if (bar) bar.style.width = (j.percent || 0) + "%";
          renderLogs(j.recent);
          if (j.status === "done") {
            clearInterval(timer);
            setField("statusLabel", "已完成");
            card.setAttribute("data-job-status", "done");
            setTimeout(function () {
              window.location.href = "/library?job=" + encodeURIComponent(id);
            }, 1000);
          }
        })
        .catch(function () {});
    }, 3000);
  }

  document.addEventListener("DOMContentLoaded", function () {
    initDrawer();
    initConfirm();
    initCopy();
    initModal();
    initBusyForms();
    initResultFilter();
    initLinkJobCard();
  });
})();
