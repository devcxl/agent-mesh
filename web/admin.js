// Admin console orchestration (issue #123, Phase A). Owns the four sections,
// their filters/selection, permission computation from GetMe memberships, and
// the mutations that the Hub re-authorizes. Rendering lives in admin-render.js
// and dialogs in admin-dialogs.js; transport lives in admin-api.js.
//
// RBAC: the nav and controls are hidden for non-admins, but that is cosmetic.
// Every write is re-checked by the Hub; a 403 always surfaces as a toast or an
// inline dialog error instead of being swallowed.

import { describeError } from "./api.js";
import { isUUID } from "./dom.js";
import { t } from "./i18n/index.js";
import {
  archiveWorkspace,
  createEnrollmentToken,
  createWorkspace,
  listDevices,
  listMembers,
  listWorkspaces,
  loadIdentity,
  manageDeviceWorkspace,
  manageMember,
  revokeDevice,
  updateWorkspace,
} from "./admin-api.js";
import { confirmAction, openAddMember, openCreateWorkspace, openEnrollment } from "./admin-dialogs.js";
import { openAgentDialog } from "./admin-agents-dialogs.js";
import {
  canWriteAgents,
  ensureAgentSelection,
  loadAgentsSection,
} from "./admin-agents.js";
import { render } from "./admin-render.js";
import { loadUsageSection } from "./admin-usage.js";
import { loadMemorySection } from "./admin-memory.js";
import { loadDelegationsSection, selectDelegation } from "./admin-a2a.js";
import { loadAuditSection } from "./admin-audit.js";
import { loadDeliverySection } from "./admin-delivery.js";
import {
  canCreateCatalog,
  canWriteSecret,
  ensureCatalogSelection,
  loadCatalogSection,
  loadNotificationsSection,
  loadSecretsSection,
} from "./admin-catalog.js";
import {
  openChannelDialog,
  openModelDialog,
  openProviderDialog,
  openSecretDialog,
} from "./admin-catalog-dialogs.js";

const BUDGET_RE = /^\d{1,12}(\.\d{1,6})?$/;
const ADMIN_ROLES = new Set(["owner", "admin"]);
const SYSTEM_ADMIN_ROLES = new Set(["owner", "admin"]);

export class AdminView {
  constructor(options = {}) {
    this.showToast = options.showToast || (() => {});
    this.getState = options.getState || (() => ({}));
    this.onWorkspaceChange = options.onWorkspaceChange || (() => {});
    this.onWorkspacesChanged = options.onWorkspacesChanged || (() => {});
    this.onAccessChange = options.onAccessChange || (() => {});
    this.refs = {
      root: document.getElementById("admin-root"),
      denied: document.getElementById("admin-denied"),
      body: document.getElementById("admin-body"),
      tabs: document.getElementById("admin-tabs"),
      primary: document.getElementById("admin-primary-action"),
      refresh: document.getElementById("admin-refresh"),
      search: document.getElementById("admin-search"),
      filters: document.getElementById("admin-filters"),
      rows: document.getElementById("admin-rows"),
      detail: document.getElementById("admin-detail"),
    };

    this.identity = null;
    this.section = "workspaces";
    this.workspaceId = "";
    this.workspaces = [];
    this.members = [];
    this.devices = [];
    this.agents = [];
    this.builtinTools = [];
    this.providers = [];
    this.models = [];
    this.globalSecrets = [];
    this.workspaceSecrets = [];
    this.secrets = [];
    this.channels = [];
    this.channelTest = null;
    this.modelView = "providers";
    this.secretScope = "workspace";
    this.channelFilter = "all";
    this.membersQuery = "";
    this.deviceFilter = "all";
    this.selection = {
      workspaces: "",
      members: "",
      devices: "",
      agents: "",
      usage: "",
      memory: "",
      a2a: "",
      audit: "",
      providers: "",
      models: "",
      secrets: "",
      channels: "",
      deliveries: "",
    };
    this.resetPhaseBState();
    this.enrollment = null;
    this.loading = false;
    this.error = "";
    this.loadSeq = 0;
    this.membersRequestSeq = 0;
    this.devicesRequestSeq = 0;
    this.agentsRequestSeq = 0;
    this.memberSearchTimer = 0;
    this.memorySearchTimer = 0;

    this.bind();
  }

  // resetPhaseBState clears the usage/memory/A2A view models. It runs on
  // workspace switches so ids and totals from the previous tenant never leak
  // into the new one.
  resetPhaseBState() {
    this.usage = null;
    this.usageGroupBy = "model";
    this.usagePeriodStart = "";
    this.usagePeriodEnd = "";
    this.usageRecords = [];
    this.usageRecordKind = "all";
    this.usageRecordFrom = "";
    this.usageRecordTo = "";
    this.usageRecordOffset = 0;
    // usageRecordsOffset is the page the rows in usageRecords were loaded for.
    // It trails usageRecordOffset while a page request is in flight so the
    // pager never claims a page the table does not show yet.
    this.usageRecordsOffset = 0;
    this.usageRecordTotal = 0;
    this.usagePageSize = 10;

    this.memories = [];
    this.memoryResults = null;
    this.memorySearched = false;
    this.memoryTotal = 0;
    this.memoryOffset = 0;
    this.memoryPageSize = 25;
    this.memoryScope = "workspace";
    this.memoryType = "all";
    this.memoryTrust = "all";
    this.memorySuperseded = false;
    this.memoryQuery = "";

    this.delegations = [];
    this.delegationTotal = 0;
    this.delegationOffset = 0;
    this.delegationPageSize = 25;
    this.delegationStatus = "";
    this.delegationParentId = "";
    this.delegationTargetId = "";
    this.delegationFrom = "";
    this.delegationTo = "";
    this.delegationDetail = null;
    this.delegationDetailError = "";
    this.delegationDetailLoading = false;
    this.delegationDetailSeq = 0;

    this.auditEvents = [];
    this.auditTotal = 0;
    this.auditOffset = 0;
    this.auditPageSize = 10;
    this.auditSource = "all";
    this.auditEventType = "";
    this.auditActorUserId = "";
    this.auditActorDeviceId = "";
    this.auditFrom = "";
    this.auditTo = "";

    this.deliveries = [];
    this.deliveryChannels = [];
    this.deliveryTotal = 0;
    this.deliveryOffset = 0;
    this.deliveryPageSize = 10;
    this.deliveryChannelId = "";
    this.deliveryStatus = "all";
    this.deliveryFrom = "";
    this.deliveryTo = "";

    this.usageSnapshots = [];
    this.usageSnapshotOffset = 0;
    this.usageSnapshotsOffset = 0;
    this.usageSnapshotTotal = 0;
    this.usageSnapshotPageSize = 10;
    this.usageSnapshotFrom = "";
    this.usageSnapshotTo = "";
    this.usageSnapshotPeriod = null;

    this.memorySearchMode = "";
    this.memoryDegradedReason = "";
    this.memoryReembedLimit = 50;
    this.memoryReembedding = false;
    this.memoryReembedResult = null;
    this.memoryReembedError = "";

    if (this.selection) {
      this.selection.usage = "";
      this.selection.memory = "";
      this.selection.a2a = "";
      this.selection.audit = "";
      this.selection.deliveries = "";
    }
  }

  bind() {
    for (const button of this.refs.tabs?.querySelectorAll("[data-admin-section]") || []) {
      button.addEventListener("click", () => this.setSection(button.dataset.adminSection));
    }
    this.refs.tabs?.addEventListener("keydown", (event) => {
      if (event.key !== "ArrowRight" && event.key !== "ArrowLeft") return;
      const tabs = [...this.refs.tabs.querySelectorAll("[data-admin-section]")];
      const current = tabs.indexOf(document.activeElement);
      if (current < 0) return;
      event.preventDefault();
      const step = event.key === "ArrowRight" ? 1 : -1;
      const next = (current + step + tabs.length) % tabs.length;
      tabs[next].focus();
      this.setSection(tabs[next].dataset.adminSection);
    });
    this.refs.refresh?.addEventListener("click", () => this.reload());
    this.refs.primary?.addEventListener("click", () => this.runPrimaryAction());
    this.refs.search?.addEventListener("input", () => this.onSearchInput());
  }

  get selectedKey() {
    if (this.section === "models") {
      return this.modelView === "providers" ? "providers" : "models";
    }
    if (this.section === "notifications") return "channels";
    return this.section;
  }

  get selectedId() {
    return this.selection[this.selectedKey] || "";
  }

  set selectedId(value) {
    this.selection[this.selectedKey] = value || "";
  }

  // --- permissions -------------------------------------------------------

  isSystemAdmin() {
    return SYSTEM_ADMIN_ROLES.has(this.identity?.user?.systemRole || "");
  }

  hasAccess(workspaceId = "") {
    if (!this.identity) return false;
    if (this.isSystemAdmin()) return true;
    const memberships = this.identity.memberships || [];
    if (workspaceId) {
      return memberships.some(
        (item) => item.workspaceId === workspaceId && ADMIN_ROLES.has(item.role),
      );
    }
    return memberships.some((item) => ADMIN_ROLES.has(item.role));
  }

  roleFor(workspaceId) {
    return (
      (this.identity?.memberships || []).find((item) => item.workspaceId === workspaceId)?.role || ""
    );
  }

  canEditWorkspace(workspaceId = this.activeWorkspaceId()) {
    return Boolean(workspaceId) && ADMIN_ROLES.has(this.roleFor(workspaceId));
  }

  canManageDevice(device) {
    if (!this.canEditWorkspace(this.activeWorkspaceId())) return false;
    if (this.isSystemAdmin()) return true;
    return Boolean(device?.ownerUserId) && device.ownerUserId === this.identity?.user?.id;
  }

  activeWorkspaceId() {
    return this.workspaceId || this.resolveWorkspaceId();
  }

  resolveWorkspaceId(preferred) {
    const state = this.getState() || {};
    const target = preferred === undefined ? state.workspaceId || "" : preferred || "";
    const memberships = this.identity?.memberships || [];
    if (target && memberships.some((item) => item.workspaceId === target)) return target;
    const adminMembership = memberships.find((item) => ADMIN_ROLES.has(item.role));
    return adminMembership?.workspaceId || memberships[0]?.workspaceId || target;
  }

  workspaceName(workspaceId) {
    const local = this.workspaces.find((item) => item.id === workspaceId);
    if (local) return local.name || "";
    const state = this.getState() || {};
    return (state.workspaces || []).find((item) => item.id === workspaceId)?.name || "";
  }

  // --- lifecycle ---------------------------------------------------------

  async refreshIdentity() {
    try {
      this.identity = await loadIdentity();
    } catch {
      this.identity = null;
    }
    this.onAccessChange(this.hasAccess((this.getState() || {}).workspaceId || ""));
    return this.identity;
  }

  setWorkspace(workspaceId) {
    const next = this.resolveWorkspaceId(workspaceId);
    if (next !== this.workspaceId) {
      // Invalidate every in-flight load before clearing tenant-scoped state so
      // a late response from the previous workspace cannot repopulate it.
      this.loadSeq += 1;
      this.membersRequestSeq += 1;
      this.devicesRequestSeq += 1;
      this.agentsRequestSeq += 1;
      this.members = [];
      this.devices = [];
      this.agents = [];
      this.builtinTools = [];
      this.selection.members = "";
      this.selection.devices = "";
      this.selection.agents = "";
      this.loading = false;
      this.resetPhaseBState();
    }
    this.workspaceId = next;
    this.onAccessChange(this.hasAccess(workspaceId || ""));
  }

  async open() {
    if (!this.identity) await this.refreshIdentity();
    const next = this.resolveWorkspaceId((this.getState() || {}).workspaceId || "");
    if (next !== this.workspaceId) this.setWorkspace(next);
    if (!this.hasAccess((this.getState() || {}).workspaceId || "")) {
      render(this);
      return;
    }
    render(this);
    await this.load();
  }

  reset() {
    this.identity = null;
    this.section = "workspaces";
    this.workspaceId = "";
    this.workspaces = [];
    this.members = [];
    this.devices = [];
    this.agents = [];
    this.builtinTools = [];
    this.providers = [];
    this.models = [];
    this.globalSecrets = [];
    this.workspaceSecrets = [];
    this.secrets = [];
    this.channels = [];
    this.channelTest = null;
    this.modelView = "providers";
    this.secretScope = "workspace";
    this.channelFilter = "all";
    this.membersQuery = "";
    this.deviceFilter = "all";
    this.selection = {
      workspaces: "",
      members: "",
      devices: "",
      agents: "",
      usage: "",
      memory: "",
      a2a: "",
      audit: "",
      providers: "",
      models: "",
      secrets: "",
      channels: "",
      deliveries: "",
    };
    this.resetPhaseBState();
    this.memorySearchTimer = 0;
    this.enrollment = null;
    this.loading = false;
    this.error = "";
    this.loadSeq += 1;
    this.membersRequestSeq += 1;
    this.devicesRequestSeq += 1;
    this.agentsRequestSeq += 1;
    this.onAccessChange(false);
  }

  refresh() {
    render(this);
  }

  reload() {
    return this.load();
  }

  async load() {
    if (!this.identity) await this.refreshIdentity();
    if (!this.hasAccess((this.getState() || {}).workspaceId || "")) {
      this.loading = false;
      render(this);
      return;
    }
    const nextWorkspaceId = this.resolveWorkspaceId(
      this.workspaceId || (this.getState() || {}).workspaceId,
    );
    if (nextWorkspaceId !== this.workspaceId) this.setWorkspace(nextWorkspaceId);
    this.workspaceId = nextWorkspaceId;
    const workspaceId = this.workspaceId;
    const seq = ++this.loadSeq;
    this.loading = true;
    this.error = "";
    render(this);
    try {
      if (this.section === "workspaces") await this.loadWorkspaces();
      else if (this.section === "members") await this.loadMembers({ seq, workspaceId });
      else if (this.section === "devices") await this.loadDevices({ seq, workspaceId });
      else if (this.section === "models") await loadCatalogSection(this);
      else if (this.section === "secrets") await loadSecretsSection(this);
      else if (this.section === "notifications") await loadNotificationsSection(this);
      else if (this.section === "usage") await loadUsageSection(this, seq);
      else if (this.section === "memory") await loadMemorySection(this);
      else if (this.section === "a2a") await loadDelegationsSection(this);
      else if (this.section === "audit") await loadAuditSection(this);
      else if (this.section === "deliveries") await loadDeliverySection(this);
      else await this.loadAgents({ seq, workspaceId });
      if (seq !== this.loadSeq) return;
      this.ensureSelection();
    } catch (err) {
      if (seq !== this.loadSeq) return;
      this.error = describeError(err);
    } finally {
      if (seq === this.loadSeq) {
        this.loading = false;
        render(this);
      }
    }
  }

  ensureSelection() {
    if (this.section === "agents") {
      ensureAgentSelection(this);
      return;
    }
    if (this.section === "usage") return;
    if (this.section === "memory" || this.section === "a2a") return;
    if (this.section === "audit" || this.section === "deliveries") return;
    if (this.section === "models" || this.section === "secrets" || this.section === "notifications") {
      ensureCatalogSelection(this);
      return;
    }
    const list = this.section === "workspaces" ? this.workspaces : this.section === "members" ? this.members : this.devices;
    const key = this.section === "members" ? "userId" : "id";
    if (this.selectedId && !list.some((item) => item[key] === this.selectedId)) {
      this.selectedId = "";
    }
  }

  async loadWorkspaces() {
    this.workspaces = await listWorkspaces({ includeArchived: true });
  }

  isDataRequestCurrent(kind, requestSeq, workspaceId, loadSeq) {
    if (requestSeq !== this[`${kind}RequestSeq`]) return false;
    if (workspaceId !== this.activeWorkspaceId()) return false;
    if (loadSeq !== undefined && loadSeq !== this.loadSeq) return false;
    return true;
  }

  async loadMembers(options = {}) {
    const workspaceId = options.workspaceId || this.activeWorkspaceId();
    const requestSeq = ++this.membersRequestSeq;
    const loadSeq = options.seq;
    if (!this.canEditWorkspace(workspaceId)) {
      if (this.isDataRequestCurrent("members", requestSeq, workspaceId, loadSeq)) {
        this.members = [];
        return true;
      }
      return false;
    }
    const result = await listMembers(workspaceId, { query: this.membersQuery });
    if (!this.isDataRequestCurrent("members", requestSeq, workspaceId, loadSeq)) return false;
    this.members = result.members;
    return true;
  }

  async loadDevices(options = {}) {
    const workspaceId = options.workspaceId || this.activeWorkspaceId();
    const requestSeq = ++this.devicesRequestSeq;
    const loadSeq = options.seq;
    const result = await listDevices(workspaceId, { filter: this.deviceFilter });
    if (!this.isDataRequestCurrent("devices", requestSeq, workspaceId, loadSeq)) return false;
    this.devices = result.devices;
    return true;
  }

  async loadAgents(options = {}) {
    const workspaceId = options.workspaceId || this.activeWorkspaceId();
    const requestSeq = ++this.agentsRequestSeq;
    const loadSeq = options.seq;
    const applied = await loadAgentsSection(this, {
      workspaceId,
      isCurrent: () => this.isDataRequestCurrent("agents", requestSeq, workspaceId, loadSeq),
    });
    return Boolean(applied);
  }

  // --- navigation --------------------------------------------------------

  setSection(section) {
    if (!section || section === this.section) return;
    this.section = section;
    this.error = "";
    render(this);
    return this.load();
  }

  select(id) {
    this.selectedId = id;
    if (this.section === "a2a") {
      selectDelegation(this, id);
      return;
    }
    render(this);
  }

  setDeviceFilter(filter) {
    if (filter === this.deviceFilter) return;
    this.deviceFilter = filter;
    this.loading = true;
    render(this);
    this.load();
  }

  setModelView(viewName) {
    const next = viewName === "models" ? "models" : "providers";
    if (next === this.modelView) return;
    this.modelView = next;
    this.error = "";
    render(this);
  }

  setSecretScope(scope) {
    const next = scope === "global" ? "global" : "workspace";
    if (next === this.secretScope) return;
    this.secretScope = next;
    this.loading = true;
    render(this);
    this.load();
  }

  setChannelFilter(filter) {
    const next = filter === "enabled" ? "enabled" : "all";
    if (next === this.channelFilter) return;
    this.channelFilter = next;
    render(this);
  }

  canCreateActiveSecret() {
    return canWriteSecret(this, this.secretScope === "global" ? "global" : "workspace");
  }

  onSearchInput() {
    if (this.section === "members") {
      this.onMemberSearch();
      return;
    }
    if (this.section === "memory") this.onMemorySearch();
  }

  onMemorySearch() {
    this.memoryQuery = String(this.refs.search?.value || "");
    if (this.memorySearchTimer) window.clearTimeout(this.memorySearchTimer);
    this.memorySearchTimer = window.setTimeout(() => {
      this.memorySearchTimer = 0;
      if (this.section !== "memory") return;
      this.load();
    }, 250);
  }

  onMemberSearch() {
    this.membersQuery = String(this.refs.search?.value || "");
    if (this.memberSearchTimer) window.clearTimeout(this.memberSearchTimer);
    const workspaceId = this.activeWorkspaceId();
    this.memberSearchTimer = window.setTimeout(() => {
      this.memberSearchTimer = 0;
      if (this.section !== "members" || this.activeWorkspaceId() !== workspaceId) return;
      this.loadMembers({ workspaceId })
        .then((applied) => {
          if (!applied || this.activeWorkspaceId() !== workspaceId) return;
          this.ensureSelection();
          render(this);
        })
        .catch((err) => {
          if (this.activeWorkspaceId() !== workspaceId) return;
          this.error = describeError(err);
          render(this);
        });
    }, 250);
  }

  runPrimaryAction() {
    if (this.section === "workspaces") openCreateWorkspace(this);
    else if (this.section === "members") openAddMember(this);
    else if (this.section === "devices") openEnrollment(this);
    else if (this.section === "agents") {
      if (canWriteAgents(this)) openAgentDialog(this);
    } else if (this.section === "models") {
      if (!canCreateCatalog(this)) return;
      if (this.modelView === "models") openModelDialog(this);
      else openProviderDialog(this);
    } else if (this.section === "secrets") {
      if (this.canCreateActiveSecret()) openSecretDialog(this);
    } else if (this.section === "notifications") {
      if (this.hasAccess((this.getState() || {}).workspaceId || "")) openChannelDialog(this);
    }
  }

  // --- workspace mutations ----------------------------------------------

  validateBudget(value) {
    const budget = String(value || "").trim();
    if (!budget) return "";
    if (!BUDGET_RE.test(budget)) throw new Error(t("admin.workspaces.budgetInvalid"));
    return budget;
  }

  validateSessions(value) {
    const sessions = Number(value);
    if (!Number.isInteger(sessions) || sessions < 1 || sessions > 200) {
      throw new Error(t("admin.workspaces.sessionsInvalid"));
    }
    return sessions;
  }

  async createWorkspace(input) {
    const name = String(input.name || "").trim();
    if (!name) throw new Error(t("admin.workspaces.nameRequired"));
    const budget = this.validateBudget(input.monthlyBudgetUsd);
    const sessions = Number(input.maxConcurrentSessions || 0);
    if (sessions !== 0 && (!Number.isInteger(sessions) || sessions < 1 || sessions > 200)) {
      throw new Error(t("admin.workspaces.sessionsInvalid"));
    }
    const workspace = await createWorkspace({
      name,
      description: String(input.description || "").trim(),
      mode: input.mode || "team",
      monthlyBudgetUsd: budget,
      maxConcurrentSessions: sessions,
    });
    if (!workspace?.id) throw new Error(t("error.unexpected"));
    await this.refreshIdentity();
    await this.onWorkspacesChanged();
    await this.onWorkspaceChange(workspace.id);
    this.selectedId = workspace.id;
    this.showToast(t("admin.workspaces.created"));
    await this.load();
    return workspace;
  }

  async saveWorkspace(workspaceId, input) {
    if (!this.canEditWorkspace(workspaceId)) throw new Error(t("admin.workspaces.permission"));
    const name = String(input.name || "").trim();
    if (!name) throw new Error(t("admin.workspaces.nameRequired"));
    const budget = this.validateBudget(input.monthlyBudgetUsd);
    const sessions = this.validateSessions(input.maxConcurrentSessions);
    await updateWorkspace(workspaceId, {
      name,
      description: String(input.description || "").trim(),
      repoUrl: String(input.repoUrl || "").trim(),
      defaultBranch: String(input.defaultBranch || "").trim(),
      systemPrompt: String(input.systemPrompt || ""),
      monthlyBudgetUsd: budget,
      maxConcurrentSessions: sessions,
    });
    await this.onWorkspacesChanged();
    this.showToast(t("admin.workspaces.saved"));
    await this.load();
  }

  requestArchive(workspace, archive) {
    confirmAction(this, {
      title: archive ? t("admin.workspaces.archive.title") : t("admin.workspaces.unarchive.title"),
      body: archive ? t("admin.workspaces.archive.body") : t("admin.workspaces.unarchive.body"),
      confirmLabel: archive ? t("admin.workspaces.archive.confirm") : t("admin.workspaces.unarchive.confirm"),
      danger: archive,
      testId: archive ? "workspace-archive-dialog" : "workspace-unarchive-dialog",
      onConfirm: () => this.setArchived(workspace, archive),
    });
  }

  async setArchived(workspace, archive) {
    await archiveWorkspace(workspace.id, archive);
    this.showToast(archive ? t("admin.workspaces.archived") : t("admin.workspaces.unarchived"));
    const current = (this.getState() || {}).workspaceId || "";
    if (archive && current === workspace.id) {
      await this.onWorkspaceChange("");
    } else {
      await this.onWorkspacesChanged();
    }
    await this.load();
  }

  // --- member mutations --------------------------------------------------

  async addMember({ identity, role }) {
    const value = String(identity || "").trim();
    if (!value) throw new Error(t("admin.members.add.required"));
    const asUser = isUUID(value);
    await manageMember(this.activeWorkspaceId(), {
      userId: asUser ? value : "",
      email: asUser ? "" : value,
      role,
      action: "upsert",
    });
    this.showToast(t("admin.members.added"));
    await this.loadMembers();
    this.ensureSelection();
    render(this);
  }

  async updateMemberRole(member, role) {
    await manageMember(this.activeWorkspaceId(), {
      userId: member.userId,
      role,
      action: "upsert",
    });
    this.showToast(t("admin.members.updated"));
    await this.loadMembers();
    render(this);
  }

  requestRemoveMember(member) {
    confirmAction(this, {
      title: t("admin.members.remove.title"),
      body: t("admin.members.remove.body", {
        member: member.displayName || member.email || member.userId,
      }),
      confirmLabel: t("admin.members.remove.confirm"),
      testId: "member-remove-dialog",
      onConfirm: () => this.removeMember(member),
    });
  }

  async removeMember(member) {
    await manageMember(this.activeWorkspaceId(), {
      userId: member.userId,
      action: "remove",
    });
    this.showToast(t("admin.members.removed"));
    this.selectedId = "";
    await this.loadMembers();
    render(this);
  }

  // --- device mutations --------------------------------------------------

  async grantDevice(device, accessMode) {
    await manageDeviceWorkspace(this.activeWorkspaceId(), device.id, {
      accessMode,
      action: "upsert",
    });
    this.showToast(t("admin.devices.access.granted"));
    await this.loadDevices();
    render(this);
  }

  async removeDeviceGrant(device) {
    await manageDeviceWorkspace(this.activeWorkspaceId(), device.id, { action: "remove" });
    this.showToast(t("admin.devices.access.removed"));
    await this.loadDevices();
    render(this);
  }

  requestRevokeDevice(device) {
    confirmAction(this, {
      title: t("admin.devices.revoke.title"),
      body: t("admin.devices.revoke.body", { name: device.name || shortId(device.id) }),
      confirmLabel: t("admin.devices.revoke.confirm"),
      testId: "device-revoke-dialog",
      onConfirm: async () => {
        await revokeDevice(device.id, "revoked from the admin console");
        this.showToast(t("admin.devices.revoked"));
        await this.loadDevices();
        render(this);
      },
    });
  }

  async createEnrollment(input) {
    const response = await createEnrollmentToken(input);
    // One-time material: held only in memory and cleared on reload/reset.
    this.enrollment = {
      plaintextToken: response.plaintextToken || "",
      joinCommand: response.joinCommand || "",
      tokenId: response.tokenId || "",
      expiresAt: response.expiresAt || "",
    };
    render(this);
    this.refs.detail?.scrollTo?.({ top: 0 });
    return response;
  }

  dismissEnrollment() {
    this.enrollment = null;
    render(this);
  }

  async copy(text) {
    try {
      await navigator.clipboard.writeText(String(text || ""));
      this.showToast(t("admin.copied"));
    } catch (err) {
      this.showToast(describeError(err), "error");
    }
  }
}

function shortId(value) {
  const text = String(value || "");
  return text.length > 8 ? `${text.slice(0, 8)}…` : text;
}
