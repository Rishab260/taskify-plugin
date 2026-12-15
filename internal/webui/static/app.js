(() => {
  "use strict";

  const state = {
    activeTab: "plans",
    plans: [],
    allPlans: [],
    todos: [],
    allTodos: [],
    dependencies: [],
    sessions: [],
    reports: [],
    artifacts: [],
    decisions: [],
    rules: [],
    activity: [],
    audits: [],
    autoRefreshTimer: null,
  };

  const $ = (sel, root = document) => root.querySelector(sel);
  const $$ = (sel, root = document) => Array.from(root.querySelectorAll(sel));

  function esc(val) {
    if (val === null || val === undefined) return "";
    return String(val)
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;")
      .replace(/'/g, "&#39;");
  }

  function fmtTime(iso) {
    if (!iso) return "";
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return String(iso);
    return d.toLocaleString();
  }

  function badgeClass(value) {
    switch (value) {
      case "completed":
      case "passed":
      case "resolved":
      case "granted":
      case "auto_approved":
      case "active":
        return "badge-ok";
      case "in_progress":
      case "progress":
      case "info":
      case "open":
      case "pending":
        return "badge-info";
      case "blocked":
      case "paused":
      case "partial":
      case "open_question":
      case "blocker":
      case "high":
        return "badge-warn";
      case "failed":
      case "cancelled":
      case "denied":
      case "incident":
      case "critical":
        return "badge-danger";
      default:
        return "";
    }
  }

  function toast(message, kind = "info") {
    const container = $("#toast-container");
    const el = document.createElement("div");
    el.className = `toast ${kind}`;
    el.textContent = message;
    container.appendChild(el);
    setTimeout(() => el.remove(), 4500);
  }

  async function api(path, options = {}) {
    const opts = {
      headers: { Accept: "application/json", ...(options.headers || {}) },
      ...options,
    };
    if (opts.body !== undefined && typeof opts.body !== "string") {
      opts.headers["Content-Type"] = "application/json";
      opts.body = JSON.stringify(opts.body);
    }
    const resp = await fetch(path, opts);
    const text = await resp.text();
    let data = null;
    if (text) {
      try {
        data = JSON.parse(text);
      } catch {
        data = text;
      }
    }
    if (!resp.ok) {
      const msg = (data && data.message) || (typeof data === "string" && data) || `HTTP ${resp.status}`;
      const err = new Error(msg);
      err.status = resp.status;
      err.data = data;
      throw err;
    }
    return data;
  }

  function qs(params) {
    const sp = new URLSearchParams();
    for (const [k, v] of Object.entries(params)) {
      if (v !== undefined && v !== null && v !== "") sp.set(k, String(v));
    }
    const s = sp.toString();
    return s ? `?${s}` : "";
  }

  function sessionLabel(sessionId) {
    if (!sessionId) return "";
    const ses = state.sessions.find((s) => s.id === sessionId);
    if (!ses) return sessionId;
    return ses.agent_role ? `${ses.host}/${ses.agent_role}` : ses.host;
  }

  function planTitle(planId) {
    if (!planId) return "";
    const p = state.allPlans.find((x) => x.id === planId);
    return p ? p.title : planId;
  }

  function todoTitle(todoId) {
    if (!todoId) return "";
    const t = state.allTodos.find((x) => x.id === todoId);
    return t ? `${t.title} (${t.id})` : todoId;
  }

  // --- Modal Helpers ---

  function openModal(title, fieldsHTML, onSubmit) {
    $("#modal-title").textContent = title;
    const form = $("#modal-form");
    form.innerHTML = `${fieldsHTML}
      <div class="modal-footer">
        <button type="button" class="btn btn-secondary" id="modal-cancel">Cancel</button>
        <button type="submit" class="btn btn-primary">Save</button>
      </div>`;
    $("#modal-backdrop").classList.remove("hidden");
    $("#modal-cancel").addEventListener("click", closeModal);
    form.onsubmit = async (ev) => {
      ev.preventDefault();
      try {
        await onSubmit(new FormData(form), form);
        closeModal();
      } catch (err) {
        toast(err.message, "error");
      }
    };
  }

  function closeModal() {
    $("#modal-backdrop").classList.add("hidden");
    $("#modal-form").innerHTML = "";
  }

  // --- Data Loaders ---

  async function refreshStatusAndLookups() {
    const [statusData, allPlans, allTodos, sessions] = await Promise.all([
      api("/api/v1/status"),
      api("/api/v1/plans"),
      api("/api/v1/todos"),
      api("/api/v1/sessions?limit=100"),
    ]);

    state.allPlans = allPlans || [];
    state.allTodos = allTodos || [];
    state.sessions = sessions || [];

    $("#project-root").textContent = statusData.project_root || "Taskify";
    const c = statusData.counts || {};
    $("#count-active-plans").textContent = c.active_plans ?? 0;
    $("#count-in-progress").textContent = c.in_progress_todos ?? 0;
    $("#count-pending").textContent = c.pending_todos ?? 0;
    $("#count-blocked").textContent = c.blocked_todos ?? 0;
    $("#count-decisions").textContent = c.open_decisions ?? 0;
    $("#count-sessions").textContent = c.active_sessions ?? 0;

    syncPlanSelectOptions("#filter-todo-plan");
    syncPlanSelectOptions("#filter-report-plan");
    syncPlanSelectOptions("#filter-decision-plan");
  }

  function syncPlanSelectOptions(selector) {
    const sel = $(selector);
    if (!sel) return;
    const prev = sel.value;
    sel.innerHTML = `<option value="">All Plans</option>` +
      state.allPlans.map((p) => `<option value="${esc(p.id)}">${esc(p.title)} (${esc(p.status)})</option>`).join("");
    if (Array.from(sel.options).some((o) => o.value === prev)) {
      sel.value = prev;
    }
  }

  async function refreshActiveTab() {
    await refreshStatusAndLookups();
    switch (state.activeTab) {
      case "plans":
        await loadPlansAndTodos();
        break;
      case "reports":
        await loadReportsAndArtifacts();
        break;
      case "decisions":
        await loadDecisions();
        break;
      case "rules":
        await loadRules();
        break;
      case "activity":
        await loadActivityAndAudits();
        break;
      case "sql":
        break;
    }
  }

  // --- Tab 1: Plans & Todos ---

  async function loadPlansAndTodos() {
    const planStatus = $("#filter-plan-status").value;
    const todoPlan = $("#filter-todo-plan").value;
    const todoStatus = $("#filter-todo-status").value;

    const [plans, todos, depSQL] = await Promise.all([
      api("/api/v1/plans" + qs({ status: planStatus })),
      api("/api/v1/todos" + qs({ plan_id: todoPlan, status: todoStatus })),
      api("/api/v1/sql", {
        method: "POST",
        body: {
          query: "SELECT todo_id, depends_on_todo_id, relation_type FROM todo_dependencies",
          read_only: true,
        },
      }),
    ]);

    state.plans = plans || [];
    state.todos = todos || [];
    const cols = depSQL?.columns || [];
    const idxTodo = cols.indexOf("todo_id");
    const idxDep = cols.indexOf("depends_on_todo_id");
    const idxRel = cols.indexOf("relation_type");
    state.dependencies = (depSQL?.rows || []).map((r) => ({
      todo_id: r[idxTodo],
      depends_on_todo_id: r[idxDep],
      relation_type: r[idxRel],
    }));

    renderPlans(todoPlan);
    renderTodosTree();
  }

  function renderPlans(selectedPlanID) {
    const root = $("#plans-list");
    $("#plans-count-label").textContent = `${state.plans.length} plans`;
    if (state.plans.length === 0) {
      root.innerHTML = `<div class="empty-state">No plans match the current filter.</div>`;
      return;
    }
    root.innerHTML = state.plans.map((p) => {
      const selectedClass = selectedPlanID === p.id ? "card-selected" : "";
      return `
        <article class="card ${selectedClass}" data-plan-id="${esc(p.id)}">
          <div class="card-top">
            <h3 class="card-title">${esc(p.title)}</h3>
            <span class="mono muted">${esc(p.id)}</span>
          </div>
          <div class="card-meta">
            <span class="badge ${badgeClass(p.status)}">${esc(p.status)}</span>
            <span class="badge ${badgeClass(p.priority)}">priority: ${esc(p.priority)}</span>
            ${p.owner_session_id ? `<span class="badge">owner: ${esc(sessionLabel(p.owner_session_id))}</span>` : ""}
          </div>
          ${p.goal ? `<div class="card-body"><strong>Goal:</strong> ${esc(p.goal)}</div>` : ""}
          ${p.description ? `<div class="card-body">${esc(p.description)}</div>` : ""}
          ${p.acceptance_criteria ? `<div class="card-body muted"><strong>Acceptance:</strong> ${esc(p.acceptance_criteria)}</div>` : ""}
          <div class="card-actions">
            <button class="btn btn-secondary btn-sm" data-action="filter-plan" data-id="${esc(p.id)}">Filter Todos</button>
            <button class="btn btn-secondary btn-sm" data-action="edit-plan" data-id="${esc(p.id)}">Edit</button>
            <button class="btn btn-secondary btn-sm" data-action="add-plan-todo" data-id="${esc(p.id)}">+ Todo</button>
          </div>
        </article>`;
    }).join("");
  }

  function renderTodosTree() {
    const root = $("#todos-tree");
    $("#todos-count-label").textContent = `${state.todos.length} todos`;
    if (state.todos.length === 0) {
      root.innerHTML = `<div class="empty-state">No todos match the current filter.</div>`;
      return;
    }

    const byID = new Map(state.todos.map((t) => [t.id, t]));
    const childrenMap = new Map();
    const roots = [];

    for (const t of state.todos) {
      if (t.parent_id && byID.has(t.parent_id)) {
        if (!childrenMap.has(t.parent_id)) childrenMap.set(t.parent_id, []);
        childrenMap.get(t.parent_id).push(t);
      } else {
        roots.push(t);
      }
    }

    const depsFor = new Map();
    const blocksFor = new Map();
    for (const d of state.dependencies) {
      if (!depsFor.has(d.todo_id)) depsFor.set(d.todo_id, []);
      depsFor.get(d.todo_id).push(d);
      if (!blocksFor.has(d.depends_on_todo_id)) blocksFor.set(d.depends_on_todo_id, []);
      blocksFor.get(d.depends_on_todo_id).push(d);
    }

    const renderNode = (t, depth = 0) => {
      const deps = depsFor.get(t.id) || [];
      const blocking = blocksFor.get(t.id) || [];
      const kids = childrenMap.get(t.id) || [];

      const depBadges = deps.map((d) =>
        `<span class="badge badge-warn">depends on: ${esc(todoTitle(d.depends_on_todo_id))}</span>`
      ).join("");
      const blockBadges = blocking.map((d) =>
        `<span class="badge badge-accent">blocks: ${esc(todoTitle(d.todo_id))}</span>`
      ).join("");

      const claimBadge = t.claimed_by_session_id
        ? `<span class="badge badge-accent">claimed by ${esc(sessionLabel(t.claimed_by_session_id))}${t.claim_expires_at ? ` (exp ${esc(fmtTime(t.claim_expires_at))})` : ""}</span>`
        : "";

      const releaseBtn = t.claimed_by_session_id
        ? `<button class="btn btn-warn btn-sm" data-action="release-todo" data-id="${esc(t.id)}">Release Claim</button>`
        : "";

      const parentChip = (t.parent_id && !byID.has(t.parent_id))
        ? `<span class="badge">parent: ${esc(todoTitle(t.parent_id))}</span>`
        : "";

      return `
        <div class="todo-node" data-depth="${depth}">
          <article class="card">
            <div class="card-top">
              <h3 class="card-title">${esc(t.title)}</h3>
              <span class="mono muted">${esc(t.id)}</span>
            </div>
            <div class="card-meta">
              <span class="badge ${badgeClass(t.status)}">${esc(t.status)}</span>
              <span class="badge ${badgeClass(t.priority)}">priority: ${esc(t.priority)}</span>
              ${t.plan_id ? `<span class="badge">plan: ${esc(planTitle(t.plan_id))}</span>` : ""}
              ${parentChip}
              ${claimBadge}
              ${depBadges}
              ${blockBadges}
            </div>
            ${t.description ? `<div class="card-body">${esc(t.description)}</div>` : ""}
            ${t.verification_criteria ? `<div class="card-body muted"><strong>Verify:</strong> ${esc(t.verification_criteria)}</div>` : ""}
            <div class="card-actions">
              <button class="btn btn-secondary btn-sm" data-action="edit-todo" data-id="${esc(t.id)}">Edit</button>
              <button class="btn btn-secondary btn-sm" data-action="add-subtask" data-id="${esc(t.id)}" data-plan-id="${esc(t.plan_id || "")}">+ Subtask</button>
              <button class="btn btn-secondary btn-sm" data-action="add-dep" data-id="${esc(t.id)}">+ Blocker</button>
              ${releaseBtn}
            </div>
          </article>
          ${kids.length > 0 ? `<div class="todo-children">${kids.map((k) => renderNode(k, depth + 1)).join("")}</div>` : ""}
        </div>`;
    };

    root.innerHTML = roots.map((r) => renderNode(r, 0)).join("");
  }

  function openPlanModal(existing = null) {
    const isEdit = Boolean(existing);
    const statuses = ["draft", "active", "paused", "completed", "archived", "cancelled"];
    const priorities = ["low", "medium", "high", "critical"];
    openModal(isEdit ? `Edit Plan ${existing.id}` : "New Plan", `
      <div class="form-field">
        <label>Title *</label>
        <input type="text" name="title" required value="${esc(existing?.title || "")}">
      </div>
      <div class="form-field">
        <label>Goal</label>
        <textarea name="goal" rows="2">${esc(existing?.goal || "")}</textarea>
      </div>
      <div class="form-field">
        <label>Description</label>
        <textarea name="description" rows="3">${esc(existing?.description || "")}</textarea>
      </div>
      <div class="form-field">
        <label>Acceptance Criteria</label>
        <textarea name="acceptance_criteria" rows="2">${esc(existing?.acceptance_criteria || "")}</textarea>
      </div>
      <div class="form-field">
        <label>Status</label>
        <select name="status">
          ${statuses.map((s) => `<option value="${s}" ${(existing?.status || "active") === s ? "selected" : ""}>${s}</option>`).join("")}
        </select>
      </div>
      <div class="form-field">
        <label>Priority</label>
        <select name="priority">
          ${priorities.map((p) => `<option value="${p}" ${(existing?.priority || "medium") === p ? "selected" : ""}>${p}</option>`).join("")}
        </select>
      </div>
      ${isEdit ? `<label class="toggle-chip"><input type="checkbox" name="force"> Force update (override strict sync guard)</label>` : ""}
    `, async (fd) => {
      const payload = {
        title: fd.get("title"),
        goal: fd.get("goal"),
        description: fd.get("description"),
        acceptance_criteria: fd.get("acceptance_criteria"),
        status: fd.get("status"),
        priority: fd.get("priority"),
      };
      if (isEdit) {
        payload.force = fd.get("force") === "on";
        const res = await api(`/api/v1/plans/${encodeURIComponent(existing.id)}`, {
          method: "PATCH",
          body: payload,
        });
        toast(`Updated plan ${existing.id}`, "ok");
        (res?.warnings || []).forEach((w) => toast(w, "warn"));
      } else {
        const created = await api("/api/v1/plans", { method: "POST", body: payload });
        toast(`Created plan ${created.id}`, "ok");
      }
      await refreshActiveTab();
    });
  }

  function openTodoModal(existing = null, defaults = {}) {
    const isEdit = Boolean(existing);
    const statuses = ["pending", "in_progress", "blocked", "completed", "skipped", "failed"];
    const priorities = ["low", "medium", "high", "critical"];
    const selectedPlan = existing?.plan_id ?? defaults.plan_id ?? ($("#filter-todo-plan").value || "");
    const selectedParent = existing?.parent_id ?? defaults.parent_id ?? "";

    const planOptions = [`<option value="">(No plan)</option>`]
      .concat(state.allPlans.map((p) => `<option value="${esc(p.id)}" ${selectedPlan === p.id ? "selected" : ""}>${esc(p.title)} (${esc(p.id)})</option>`))
      .join("");

    const parentOptions = [`<option value="">(Top-level todo)</option>`]
      .concat(
        state.allTodos
          .filter((t) => !existing || t.id !== existing.id)
          .map((t) => `<option value="${esc(t.id)}" ${selectedParent === t.id ? "selected" : ""}>${esc(t.title)} (${esc(t.id)})</option>`)
      ).join("");

    openModal(isEdit ? `Edit Todo ${existing.id}` : "New Todo", `
      <div class="form-field">
        <label>Plan</label>
        <select name="plan_id">${planOptions}</select>
      </div>
      <div class="form-field">
        <label>Parent Todo (optional subtask)</label>
        <select name="parent_id">${parentOptions}</select>
      </div>
      <div class="form-field">
        <label>Title *</label>
        <input type="text" name="title" required value="${esc(existing?.title || "")}">
      </div>
      <div class="form-field">
        <label>Description</label>
        <textarea name="description" rows="3">${esc(existing?.description || "")}</textarea>
      </div>
      <div class="form-field">
        <label>Verification Criteria</label>
        <textarea name="verification_criteria" rows="2">${esc(existing?.verification_criteria || "")}</textarea>
      </div>
      <div class="form-field">
        <label>Status</label>
        <select name="status">
          ${statuses.map((s) => `<option value="${s}" ${(existing?.status || "pending") === s ? "selected" : ""}>${s}</option>`).join("")}
        </select>
      </div>
      <div class="form-field">
        <label>Priority</label>
        <select name="priority">
          ${priorities.map((p) => `<option value="${p}" ${(existing?.priority || "medium") === p ? "selected" : ""}>${p}</option>`).join("")}
        </select>
      </div>
      <div class="form-field">
        <label>Sort Order</label>
        <input type="number" name="sort_order" value="${esc(existing?.sort_order ?? 0)}">
      </div>
      ${isEdit ? `<label class="toggle-chip"><input type="checkbox" name="force"> Force update (override strict sync guard)</label>` : ""}
    `, async (fd) => {
      const payload = {
        plan_id: fd.get("plan_id"),
        parent_id: fd.get("parent_id"),
        title: fd.get("title"),
        description: fd.get("description"),
        verification_criteria: fd.get("verification_criteria"),
        status: fd.get("status"),
        priority: fd.get("priority"),
        sort_order: Number(fd.get("sort_order") || 0),
      };
      if (isEdit) {
        payload.force = fd.get("force") === "on";
        const res = await api(`/api/v1/todos/${encodeURIComponent(existing.id)}`, {
          method: "PATCH",
          body: payload,
        });
        toast(`Updated todo ${existing.id}`, "ok");
        (res?.warnings || []).forEach((w) => toast(w, "warn"));
      } else {
        const created = await api("/api/v1/todos", { method: "POST", body: payload });
        toast(`Created todo ${created.id}`, "ok");
      }
      await refreshActiveTab();
    });
  }

  function openDependencyModal(todoId) {
    const candidates = state.allTodos.filter((t) => t.id !== todoId);
    if (candidates.length === 0) {
      toast("No other todos available to link as a dependency.", "warn");
      return;
    }
    openModal(`Add Blocker / Dependency for ${todoId}`, `
      <div class="form-field">
        <label>Depends On Todo *</label>
        <select name="depends_on_todo_id" required>
          ${candidates.map((t) => `<option value="${esc(t.id)}">${esc(t.title)} (${esc(t.id)})</option>`).join("")}
        </select>
      </div>
      <div class="form-field">
        <label>Relation Type</label>
        <select name="relation_type">
          <option value="depends_on">depends_on</option>
          <option value="blocks">blocks</option>
        </select>
      </div>
    `, async (fd) => {
      await api(`/api/v1/todos/${encodeURIComponent(todoId)}/dependencies`, {
        method: "POST",
        body: {
          depends_on_todo_id: fd.get("depends_on_todo_id"),
          relation_type: fd.get("relation_type"),
        },
      });
      toast(`Added dependency to ${todoId}`, "ok");
      await refreshActiveTab();
    });
  }

  // --- Tab 2: Reports & Artifacts ---

  async function loadReportsAndArtifacts() {
    const planId = $("#filter-report-plan").value;
    const reportType = $("#filter-report-type").value;
    const outcome = $("#filter-report-outcome").value;
    const artifactType = $("#filter-artifact-type").value;

    const [reports, artifacts] = await Promise.all([
      api("/api/v1/reports" + qs({ plan_id: planId, report_type: reportType, outcome })),
      api("/api/v1/artifacts" + qs({ plan_id: planId, artifact_type: artifactType })),
    ]);

    state.reports = reports || [];
    state.artifacts = artifacts || [];
    renderReports();
    renderArtifacts();
  }

  function renderReports() {
    const root = $("#reports-list");
    $("#reports-count-label").textContent = `${state.reports.length} reports`;
    if (state.reports.length === 0) {
      root.innerHTML = `<div class="empty-state">No reports recorded yet.</div>`;
      return;
    }
    root.innerHTML = state.reports.map((r) => `
      <article class="card">
        <div class="card-top">
          <h3 class="card-title">${esc(r.title)}</h3>
          <span class="mono muted">${esc(r.id)}</span>
        </div>
        <div class="card-meta">
          <span class="badge badge-accent">${esc(r.report_type)}</span>
          <span class="badge ${badgeClass(r.outcome)}">${esc(r.outcome)}</span>
          ${r.plan_id ? `<span class="badge">plan: ${esc(planTitle(r.plan_id))}</span>` : ""}
          ${r.todo_id ? `<span class="badge">todo: ${esc(r.todo_id)}</span>` : ""}
          ${r.session_id ? `<span class="badge">by: ${esc(sessionLabel(r.session_id))}</span>` : ""}
          <span class="muted">${esc(fmtTime(r.created_at))}</span>
        </div>
        ${r.summary ? `<div class="card-body">${esc(r.summary)}</div>` : ""}
        ${r.details_md ? `<details class="card-body"><summary>Details (Markdown)</summary><pre class="code-block">${esc(r.details_md)}</pre></details>` : ""}
      </article>
    `).join("");
  }

  function renderArtifacts() {
    const root = $("#artifacts-list");
    $("#artifacts-count-label").textContent = `${state.artifacts.length} artifacts`;
    if (state.artifacts.length === 0) {
      root.innerHTML = `<div class="empty-state">No artifacts attached yet.</div>`;
      return;
    }
    root.innerHTML = state.artifacts.map((a) => `
      <article class="card">
        <div class="card-top">
          <span class="mono">${esc(a.path_or_uri)}</span>
          <span class="mono muted">${esc(a.id)}</span>
        </div>
        <div class="card-meta">
          <span class="badge badge-info">${esc(a.artifact_type)}</span>
          ${a.plan_id ? `<span class="badge">plan: ${esc(planTitle(a.plan_id))}</span>` : ""}
          ${a.todo_id ? `<span class="badge">todo: ${esc(a.todo_id)}</span>` : ""}
          ${a.report_id ? `<span class="badge">report: ${esc(a.report_id)}</span>` : ""}
          <span class="muted">${esc(fmtTime(a.created_at))}</span>
        </div>
        ${a.description ? `<div class="card-body">${esc(a.description)}</div>` : ""}
        ${a.metadata_json && a.metadata_json !== "{}" ? `<pre class="code-block">${esc(a.metadata_json)}</pre>` : ""}
      </article>
    `).join("");
  }

  function openReportModal() {
    const planOptions = [`<option value="">(None)</option>`]
      .concat(state.allPlans.map((p) => `<option value="${esc(p.id)}">${esc(p.title)}</option>`)).join("");
    const todoOptions = [`<option value="">(None)</option>`]
      .concat(state.allTodos.map((t) => `<option value="${esc(t.id)}">${esc(t.title)} (${esc(t.id)})</option>`)).join("");

    openModal("New Report", `
      <div class="form-field"><label>Title *</label><input type="text" name="title" required></div>
      <div class="form-field"><label>Report Type</label>
        <select name="report_type">
          <option value="progress">progress</option>
          <option value="completion">completion</option>
          <option value="verification">verification</option>
          <option value="handoff">handoff</option>
          <option value="incident">incident</option>
        </select>
      </div>
      <div class="form-field"><label>Outcome</label>
        <select name="outcome">
          <option value="info">info</option>
          <option value="passed">passed</option>
          <option value="partial">partial</option>
          <option value="failed">failed</option>
        </select>
      </div>
      <div class="form-field"><label>Plan</label><select name="plan_id">${planOptions}</select></div>
      <div class="form-field"><label>Todo</label><select name="todo_id">${todoOptions}</select></div>
      <div class="form-field"><label>Summary</label><textarea name="summary" rows="2"></textarea></div>
      <div class="form-field"><label>Details (Markdown)</label><textarea name="details_md" rows="4"></textarea></div>
    `, async (fd) => {
      const created = await api("/api/v1/reports", {
        method: "POST",
        body: {
          title: fd.get("title"),
          report_type: fd.get("report_type"),
          outcome: fd.get("outcome"),
          plan_id: fd.get("plan_id"),
          todo_id: fd.get("todo_id"),
          summary: fd.get("summary"),
          details_md: fd.get("details_md"),
        },
      });
      toast(`Created report ${created.id}`, "ok");
      await refreshActiveTab();
    });
  }

  function openArtifactModal() {
    const planOptions = [`<option value="">(None)</option>`]
      .concat(state.allPlans.map((p) => `<option value="${esc(p.id)}">${esc(p.title)}</option>`)).join("");
    const todoOptions = [`<option value="">(None)</option>`]
      .concat(state.allTodos.map((t) => `<option value="${esc(t.id)}">${esc(t.title)} (${esc(t.id)})</option>`)).join("");

    openModal("Attach Artifact", `
      <div class="form-field"><label>Artifact Type</label>
        <select name="artifact_type">
          <option value="file">file</option>
          <option value="commit">commit</option>
          <option value="diff">diff</option>
          <option value="log">log</option>
          <option value="url">url</option>
          <option value="output">output</option>
        </select>
      </div>
      <div class="form-field"><label>Path or URI *</label><input type="text" name="path_or_uri" required placeholder="e.g. internal/webui/webui.go"></div>
      <div class="form-field"><label>Description</label><textarea name="description" rows="2"></textarea></div>
      <div class="form-field"><label>Plan</label><select name="plan_id">${planOptions}</select></div>
      <div class="form-field"><label>Todo</label><select name="todo_id">${todoOptions}</select></div>
    `, async (fd) => {
      const created = await api("/api/v1/artifacts", {
        method: "POST",
        body: {
          artifact_type: fd.get("artifact_type"),
          path_or_uri: fd.get("path_or_uri"),
          description: fd.get("description"),
          plan_id: fd.get("plan_id"),
          todo_id: fd.get("todo_id"),
        },
      });
      toast(`Attached artifact ${created.id}`, "ok");
      await refreshActiveTab();
    });
  }

  // --- Tab 3: Decisions & Questions ---

  async function loadDecisions() {
    const status = $("#filter-decision-status").value;
    const kind = $("#filter-decision-kind").value;
    const planId = $("#filter-decision-plan").value;

    const decisions = await api("/api/v1/decisions" + qs({ status, kind, plan_id: planId }));
    state.decisions = decisions || [];
    renderDecisions();
  }

  function renderDecisions() {
    const root = $("#decisions-list");
    $("#decisions-count-label").textContent = `${state.decisions.length} items`;
    if (state.decisions.length === 0) {
      root.innerHTML = `<div class="empty-state">No decisions or open questions match the filter.</div>`;
      return;
    }
    root.innerHTML = state.decisions.map((d) => `
      <article class="card">
        <div class="card-top">
          <h3 class="card-title">${esc(d.title)}</h3>
          <span class="mono muted">${esc(d.id)}</span>
        </div>
        <div class="card-meta">
          <span class="badge ${badgeClass(d.kind)}">${esc(d.kind)}</span>
          <span class="badge ${badgeClass(d.status)}">${esc(d.status)}</span>
          ${d.plan_id ? `<span class="badge">plan: ${esc(planTitle(d.plan_id))}</span>` : ""}
          ${d.todo_id ? `<span class="badge">todo: ${esc(d.todo_id)}</span>` : ""}
          <span class="muted">${esc(fmtTime(d.created_at))}</span>
        </div>
        ${d.body ? `<div class="card-body">${esc(d.body)}</div>` : ""}
        ${d.resolution ? `<div class="card-body"><strong>Resolution:</strong> ${esc(d.resolution)}</div>` : ""}
        ${d.status === "open" ? `
          <div class="card-actions">
            <button class="btn btn-primary btn-sm" data-action="resolve-decision" data-id="${esc(d.id)}">Resolve</button>
          </div>` : ""}
      </article>
    `).join("");
  }

  function openDecisionModal() {
    const planOptions = [`<option value="">(None)</option>`]
      .concat(state.allPlans.map((p) => `<option value="${esc(p.id)}">${esc(p.title)}</option>`)).join("");
    openModal("New Decision / Question", `
      <div class="form-field"><label>Kind</label>
        <select name="kind">
          <option value="open_question">open_question</option>
          <option value="decision">decision</option>
          <option value="finding">finding</option>
          <option value="blocker">blocker</option>
        </select>
      </div>
      <div class="form-field"><label>Title *</label><input type="text" name="title" required></div>
      <div class="form-field"><label>Body</label><textarea name="body" rows="3"></textarea></div>
      <div class="form-field"><label>Plan</label><select name="plan_id">${planOptions}</select></div>
    `, async (fd) => {
      const created = await api("/api/v1/decisions", {
        method: "POST",
        body: {
          kind: fd.get("kind"),
          title: fd.get("title"),
          body: fd.get("body"),
          plan_id: fd.get("plan_id"),
        },
      });
      toast(`Created ${created.kind} ${created.id}`, "ok");
      await refreshActiveTab();
    });
  }

  function openResolveDecisionModal(decisionId) {
    openModal(`Resolve ${decisionId}`, `
      <div class="form-field"><label>Resolution *</label><textarea name="resolution" rows="3" required></textarea></div>
      <div class="form-field"><label>Status</label>
        <select name="status">
          <option value="resolved">resolved</option>
          <option value="superseded">superseded</option>
        </select>
      </div>
    `, async (fd) => {
      await api(`/api/v1/decisions/${encodeURIComponent(decisionId)}/resolve`, {
        method: "POST",
        body: {
          resolution: fd.get("resolution"),
          status: fd.get("status"),
        },
      });
      toast(`Resolved ${decisionId}`, "ok");
      await refreshActiveTab();
    });
  }

  // --- Tab 4: Agent Rules ---

  async function loadRules() {
    const scope = $("#filter-rule-scope").value;
    const enabled = $("#filter-rule-enabled").value;

    const rules = await api("/api/v1/rules" + qs({ scope, enabled }));
    state.rules = rules || [];
    renderRules();
  }

  function renderRules() {
    const root = $("#rules-list");
    $("#rules-count-label").textContent = `${state.rules.length} rules`;
    if (state.rules.length === 0) {
      root.innerHTML = `<div class="empty-state">No agent rules match the filter.</div>`;
      return;
    }
    root.innerHTML = state.rules.map((r) => `
      <article class="card">
        <div class="card-top">
          <h3 class="card-title">${esc(r.name)}</h3>
          <span class="mono muted">${esc(r.id)}</span>
        </div>
        <div class="card-meta">
          <span class="badge badge-accent">scope: ${esc(r.scope)}</span>
          ${r.scope_pattern ? `<span class="badge mono">${esc(r.scope_pattern)}</span>` : ""}
          <span class="badge">priority: ${esc(r.priority)}</span>
          <span class="badge">${esc(r.source)}</span>
          <span class="badge ${r.enabled ? "badge-ok" : "badge-danger"}">${r.enabled ? "enabled" : "disabled"}</span>
        </div>
        <div class="card-body">${esc(r.content)}</div>
        <div class="card-actions">
          <label class="switch">
            <input type="checkbox" data-action="toggle-rule" data-id="${esc(r.id)}" ${r.enabled ? "checked" : ""}>
            <span>Enabled</span>
          </label>
          <button class="btn btn-secondary btn-sm" data-action="edit-rule" data-id="${esc(r.id)}">Edit</button>
        </div>
      </article>
    `).join("");
  }

  function openRuleModal(existing = null) {
    const isEdit = Boolean(existing);
    const scopes = ["project", "path", "phase", "tool"];
    openModal(isEdit ? `Edit Rule ${existing.id}` : "New Agent Rule", `
      <div class="form-field"><label>Name *</label><input type="text" name="name" required value="${esc(existing?.name || "")}"></div>
      <div class="form-field"><label>Scope</label>
        <select name="scope">
          ${scopes.map((s) => `<option value="${s}" ${(existing?.scope || "project") === s ? "selected" : ""}>${s}</option>`).join("")}
        </select>
      </div>
      <div class="form-field"><label>Scope Pattern (for path/phase/tool)</label>
        <input type="text" name="scope_pattern" value="${esc(existing?.scope_pattern || "")}" placeholder="e.g. internal/store/** or Bash">
      </div>
      <div class="form-field"><label>Priority</label>
        <input type="number" name="priority" value="${esc(existing?.priority ?? 0)}">
      </div>
      <div class="form-field"><label>Content *</label>
        <textarea name="content" rows="4" required>${esc(existing?.content || "")}</textarea>
      </div>
      <label class="toggle-chip">
        <input type="checkbox" name="enabled" ${existing ? (existing.enabled ? "checked" : "") : "checked"}>
        <span>Enabled</span>
      </label>
    `, async (fd) => {
      const payload = {
        name: fd.get("name"),
        scope: fd.get("scope"),
        scope_pattern: fd.get("scope_pattern"),
        priority: Number(fd.get("priority") || 0),
        content: fd.get("content"),
        enabled: fd.get("enabled") === "on",
        source: existing?.source || "human",
      };
      if (isEdit) payload.id = existing.id;
      const saved = await api("/api/v1/rules", { method: "POST", body: payload });
      toast(`Saved rule ${saved.id}`, "ok");
      await refreshActiveTab();
    });
  }

  // --- Tab 5: Activity & Audits ---

  async function loadActivityAndAudits() {
    const entityType = $("#filter-activity-entity").value;
    const decision = $("#filter-audit-decision").value;

    const [sessions, activity, audits] = await Promise.all([
      api("/api/v1/sessions?limit=30"),
      api("/api/v1/activity" + qs({ entity_type: entityType, limit: 100 })),
      api("/api/v1/audits" + qs({ decision, limit: 100 })),
    ]);

    state.sessions = sessions || [];
    state.activity = activity || [];
    state.audits = audits || [];
    renderSessionsStrip();
    renderActivity();
    renderAudits();
  }

  function renderSessionsStrip() {
    const root = $("#sessions-list");
    $("#sessions-count-label").textContent = `${state.sessions.length} sessions`;
    if (state.sessions.length === 0) {
      root.innerHTML = `<div class="empty-state">No sessions recorded yet.</div>`;
      return;
    }
    root.innerHTML = state.sessions.map((s) => `
      <div class="session-chip">
        <span class="badge ${badgeClass(s.status)}">${esc(s.status)}</span>
        <strong>${esc(s.host)}</strong>
        ${s.agent_role ? `<span class="muted">(${esc(s.agent_role)})</span>` : ""}
        <span class="mono muted">${esc(s.id)}</span>
      </div>
    `).join("");
  }

  function renderActivity() {
    const root = $("#activity-list");
    $("#activity-count-label").textContent = `${state.activity.length} events`;
    if (state.activity.length === 0) {
      root.innerHTML = `<div class="empty-state">No activity logs found.</div>`;
      return;
    }
    root.innerHTML = state.activity.map((a) => `
      <article class="card">
        <div class="card-top">
          <div>
            <span class="badge badge-info">${esc(a.entity_type)}</span>
            <span class="badge badge-accent">${esc(a.action)}</span>
            <span class="mono">${esc(a.entity_id)}</span>
          </div>
          <span class="muted">${esc(fmtTime(a.created_at))}</span>
        </div>
        <div class="card-meta">
          <span class="badge">actor: ${esc(a.actor)}</span>
          ${a.session_id ? `<span class="badge mono">${esc(a.session_id)} (${esc(sessionLabel(a.session_id))})</span>` : ""}
        </div>
        ${a.diff_json && a.diff_json !== "{}" ? `<pre class="code-block">${esc(a.diff_json)}</pre>` : ""}
      </article>
    `).join("");
  }

  function renderAudits() {
    const root = $("#audits-list");
    $("#audits-count-label").textContent = `${state.audits.length} audits`;
    if (state.audits.length === 0) {
      root.innerHTML = `<div class="empty-state">No permission audits found.</div>`;
      return;
    }
    root.innerHTML = state.audits.map((au) => `
      <article class="card">
        <div class="card-top">
          <div>
            <span class="badge ${badgeClass(au.decision)}">${esc(au.decision)}</span>
            <strong>${esc(au.tool_name)}</strong>
          </div>
          <span class="muted">${esc(fmtTime(au.created_at))}</span>
        </div>
        <div class="card-meta">
          <span class="badge">${esc(au.capture_source)}</span>
          ${au.session_id ? `<span class="badge mono">${esc(sessionLabel(au.session_id))}</span>` : ""}
          ${au.todo_id ? `<span class="badge mono">todo: ${esc(au.todo_id)}</span>` : ""}
        </div>
        ${au.target ? `<div class="card-body mono">target: ${esc(au.target)}</div>` : ""}
        ${au.action_summary ? `<div class="card-body">${esc(au.action_summary)}</div>` : ""}
        ${au.reason ? `<div class="card-body muted">reason: ${esc(au.reason)}</div>` : ""}
      </article>
    `).join("");
  }

  // --- Tab 6: SQL Explorer ---

  async function runSQLQuery() {
    const query = $("#sql-input").value;
    const errBox = $("#sql-error");
    const metaBox = $("#sql-meta");
    const resultsBox = $("#sql-results");

    errBox.classList.add("hidden");
    errBox.textContent = "";

    const started = performance.now();
    try {
      const res = await api("/api/v1/sql", {
        method: "POST",
        body: { query, read_only: true },
      });
      const elapsed = Math.round(performance.now() - started);
      const cols = res.columns || [];
      const rows = res.rows || [];
      metaBox.textContent = `${res.row_count ?? rows.length} row(s) returned in ${elapsed} ms`;

      if (cols.length === 0) {
        resultsBox.innerHTML = `<div class="empty-state">Query returned no columns.</div>`;
        return;
      }

      const thead = `<thead><tr>${cols.map((c) => `<th>${esc(c)}</th>`).join("")}</tr></thead>`;
      const tbody = rows.length === 0
        ? `<tbody><tr><td colspan="${cols.length}" class="muted">0 rows</td></tr></tbody>`
        : `<tbody>${rows.map((row) => `<tr>${row.map((cell) => {
            if (cell === null || cell === undefined) return `<td class="muted">NULL</td>`;
            if (typeof cell === "object") return `<td>${esc(JSON.stringify(cell))}</td>`;
            return `<td>${esc(cell)}</td>`;
          }).join("")}</tr>`).join("")}</tbody>`;
      resultsBox.innerHTML = `<table>${thead}${tbody}</table>`;
    } catch (err) {
      metaBox.textContent = "";
      resultsBox.innerHTML = "";
      errBox.textContent = err.message;
      errBox.classList.remove("hidden");
    }
  }

  // --- Event Wiring ---

  function wireEvents() {
    $$(".tab-btn").forEach((btn) => {
      btn.addEventListener("click", async () => {
        const tab = btn.dataset.tab;
        state.activeTab = tab;
        $$(".tab-btn").forEach((b) => {
          const active = b.dataset.tab === tab;
          b.classList.toggle("active", active);
          b.setAttribute("aria-selected", active ? "true" : "false");
        });
        $$(".tab-panel").forEach((p) => p.classList.toggle("active", p.id === `tab-${tab}`));
        try {
          await refreshActiveTab();
        } catch (err) {
          toast(err.message, "error");
        }
      });
    });

    $("#refresh-btn").addEventListener("click", () => {
      refreshActiveTab().catch((err) => toast(err.message, "error"));
    });

    $("#auto-refresh-toggle").addEventListener("change", (ev) => {
      if (state.autoRefreshTimer) {
        clearInterval(state.autoRefreshTimer);
        state.autoRefreshTimer = null;
      }
      if (ev.target.checked) {
        state.autoRefreshTimer = setInterval(() => {
          if (state.activeTab !== "sql") {
            refreshActiveTab().catch(() => {});
          }
        }, 15000);
      }
    });

    $("#theme-toggle").addEventListener("click", () => {
      const cur = document.documentElement.getAttribute("data-theme");
      const next = cur === "dark" ? "light" : "dark";
      document.documentElement.setAttribute("data-theme", next);
      localStorage.setItem("taskify_theme", next);
    });
    const savedTheme = localStorage.getItem("taskify_theme");
    if (savedTheme === "dark" || savedTheme === "light") {
      document.documentElement.setAttribute("data-theme", savedTheme);
    }

    $("#modal-close").addEventListener("click", closeModal);
    $("#modal-backdrop").addEventListener("click", (ev) => {
      if (ev.target === $("#modal-backdrop")) closeModal();
    });

    // Filters
    ["#filter-todo-plan", "#filter-plan-status", "#filter-todo-status"].forEach((s) =>
      $(s).addEventListener("change", () => loadPlansAndTodos().catch((e) => toast(e.message, "error")))
    );
    ["#filter-report-plan", "#filter-report-type", "#filter-report-outcome", "#filter-artifact-type"].forEach((s) =>
      $(s).addEventListener("change", () => loadReportsAndArtifacts().catch((e) => toast(e.message, "error")))
    );
    ["#filter-decision-status", "#filter-decision-kind", "#filter-decision-plan"].forEach((s) =>
      $(s).addEventListener("change", () => loadDecisions().catch((e) => toast(e.message, "error")))
    );
    ["#filter-rule-scope", "#filter-rule-enabled"].forEach((s) =>
      $(s).addEventListener("change", () => loadRules().catch((e) => toast(e.message, "error")))
    );
    ["#filter-activity-entity", "#filter-audit-decision"].forEach((s) =>
      $(s).addEventListener("change", () => loadActivityAndAudits().catch((e) => toast(e.message, "error")))
    );

    // Primary creation buttons
    $("#new-plan-btn").addEventListener("click", () => openPlanModal(null));
    $("#new-todo-btn").addEventListener("click", () => openTodoModal(null));
    $("#new-report-btn").addEventListener("click", openReportModal);
    $("#new-artifact-btn").addEventListener("click", openArtifactModal);
    $("#new-decision-btn").addEventListener("click", openDecisionModal);
    $("#new-rule-btn").addEventListener("click", () => openRuleModal(null));

    $("#expire-claims-btn").addEventListener("click", async () => {
      try {
        const res = await api("/api/v1/todos/expire-claims", { method: "POST" });
        toast(`Released ${res.released ?? 0} stale claim(s)`, "ok");
        await refreshActiveTab();
      } catch (err) {
        toast(err.message, "error");
      }
    });

    // Delegated card actions
    $("#tab-plans").addEventListener("click", async (ev) => {
      const btn = ev.target.closest("[data-action]");
      if (!btn) return;
      const action = btn.dataset.action;
      const id = btn.dataset.id;

      if (action === "filter-plan") {
        $("#filter-todo-plan").value = id;
        await loadPlansAndTodos();
      } else if (action === "edit-plan") {
        const plan = state.plans.find((p) => p.id === id) || state.allPlans.find((p) => p.id === id);
        if (plan) openPlanModal(plan);
      } else if (action === "add-plan-todo") {
        openTodoModal(null, { plan_id: id });
      } else if (action === "edit-todo") {
        const todo = state.todos.find((t) => t.id === id) || state.allTodos.find((t) => t.id === id);
        if (todo) openTodoModal(todo);
      } else if (action === "add-subtask") {
        openTodoModal(null, { parent_id: id, plan_id: btn.dataset.planId || "" });
      } else if (action === "add-dep") {
        openDependencyModal(id);
      } else if (action === "release-todo") {
        try {
          await api(`/api/v1/todos/${encodeURIComponent(id)}/release`, { method: "POST", body: {} });
          toast(`Released claim on ${id}`, "ok");
          await refreshActiveTab();
        } catch (err) {
          toast(err.message, "error");
        }
      }
    });

    $("#tab-decisions").addEventListener("click", (ev) => {
      const btn = ev.target.closest("[data-action='resolve-decision']");
      if (btn) openResolveDecisionModal(btn.dataset.id);
    });

    $("#tab-rules").addEventListener("click", (ev) => {
      const btn = ev.target.closest("button[data-action='edit-rule']");
      if (!btn) return;
      const rule = state.rules.find((r) => r.id === btn.dataset.id);
      if (rule) openRuleModal(rule);
    });

    $("#tab-rules").addEventListener("change", async (ev) => {
      const chk = ev.target.closest("input[data-action='toggle-rule']");
      if (!chk) return;
      const rule = state.rules.find((r) => r.id === chk.dataset.id);
      if (!rule) return;
      try {
        await api("/api/v1/rules", {
          method: "POST",
          body: {
            id: rule.id,
            name: rule.name,
            content: rule.content,
            scope: rule.scope,
            scope_pattern: rule.scope_pattern,
            priority: rule.priority,
            enabled: chk.checked,
            source: rule.source,
          },
        });
        toast(`Rule "${rule.name}" ${chk.checked ? "enabled" : "disabled"}`, "ok");
        await loadRules();
      } catch (err) {
        chk.checked = !chk.checked;
        toast(err.message, "error");
      }
    });

    // SQL Explorer
    $$(".chip-btn[data-sql]").forEach((btn) => {
      btn.addEventListener("click", () => {
        $("#sql-input").value = btn.dataset.sql + ";";
        runSQLQuery();
      });
    });

    $("#sql-form").addEventListener("submit", (ev) => {
      ev.preventDefault();
      runSQLQuery();
    });

    $("#sql-input").addEventListener("keydown", (ev) => {
      if ((ev.ctrlKey || ev.metaKey) && ev.key === "Enter") {
        ev.preventDefault();
        runSQLQuery();
      }
    });
  }

  document.addEventListener("DOMContentLoaded", () => {
    wireEvents();
    refreshActiveTab().catch((err) => toast(err.message, "error"));
  });
})();
