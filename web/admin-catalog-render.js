// Rendering for the admin catalog sections: model providers/models, secrets
// metadata, and notification channels. Config JSON and other user-controlled
// strings go through text nodes; secret plaintext never appears here at all.

import { el, formatTime, humanizeEnum, shortID } from "./dom.js";
import { t, tn } from "./i18n/index.js";
import {
  chip,
  countLine,
  detailState,
  errorLine,
  fact,
  fieldInput,
  inlineError,
  listState,
  rowButton,
  rowHead,
  rowMeta,
  textInput,
} from "./admin-kit.js";
import {
  canManageChannels,
  canWriteCatalog,
  canWriteGlobalSecrets,
  canWriteSecret,
  ensureCatalogSelection,
  sendChannelTest,
} from "./admin-catalog.js";
import {
  confirmDeleteChannel,
  confirmDeleteModel,
  confirmDeleteProvider,
  confirmDeleteSecret,
  openChannelDialog,
  openModelDialog,
  openProviderDialog,
  openQuickModelDialog,
  openSecretDialog,
} from "./admin-catalog-dialogs.js";

function providerTypeLabel(type) {
  return humanizeEnum(`MODEL_PROVIDER_TYPE_${String(type || "").toUpperCase()}`, "MODEL_PROVIDER_TYPE_");
}

function secretTypeLabel(type) {
  return humanizeEnum(`SECRET_TYPE_${String(type || "").toUpperCase()}`, "SECRET_TYPE_");
}

function channelTypeLabel(type) {
  return humanizeEnum(
    `NOTIFICATION_CHANNEL_TYPE_${String(type || "").toUpperCase()}`,
    "NOTIFICATION_CHANNEL_TYPE_",
  );
}

function enabledChip(enabled) {
  return enabled
    ? chip(t("admin.common.enabled"), "chip--success")
    : chip(t("admin.common.disabled"), "chip--warn");
}

function filterChip(view, { testId, active, label, onClick }) {
  return el("button", {
    class: `filter-chip${active ? " is-on" : ""}`,
    type: "button",
    text: label,
    attrs: { "data-testid": testId, "aria-pressed": active ? "true" : "false" },
    onClick,
  });
}

export function renderCatalogFilters(view, container) {
  if (view.section === "models") {
    if (canWriteCatalog(view)) {
      container.appendChild(
        el("button", {
          class: "btn btn--xs btn--primary",
          type: "button",
          text: t("admin.models.quickOpen"),
          attrs: { "data-testid": "model-quick-open" },
          onClick: () => openQuickModelDialog(view),
        }),
      );
    }
    container.appendChild(
      filterChip(view, {
        testId: "model-filter-providers",
        active: view.modelView === "providers",
        label: t("admin.models.filter.providers"),
        onClick: () => view.setModelView("providers"),
      }),
    );
    container.appendChild(
      filterChip(view, {
        testId: "model-filter-models",
        active: view.modelView === "models",
        label: t("admin.models.filter.models"),
        onClick: () => view.setModelView("models"),
      }),
    );
    const count =
      view.modelView === "providers" ? view.providers.length : view.models.length;
    const key =
      view.modelView === "providers" ? "admin.models.count" : "admin.models.modelsCount";
    container.appendChild(countLine(tn(key, count)));
    return;
  }
  if (view.section === "secrets") {
    container.appendChild(
      filterChip(view, {
        testId: "secret-filter-workspace",
        active: view.secretScope !== "global",
        label: t("admin.secrets.filter.workspace"),
        onClick: () => view.setSecretScope("workspace"),
      }),
    );
    if (canWriteGlobalSecrets(view)) {
      container.appendChild(
        filterChip(view, {
          testId: "secret-filter-global",
          active: view.secretScope === "global",
          label: t("admin.secrets.filter.global"),
          onClick: () => view.setSecretScope("global"),
        }),
      );
    }
    container.appendChild(countLine(tn("admin.secrets.count", view.secrets.length)));
    return;
  }
  container.appendChild(
    filterChip(view, {
      testId: "channel-filter-all",
      active: view.channelFilter === "all",
      label: t("admin.notifications.filter.all"),
      onClick: () => view.setChannelFilter("all"),
    }),
  );
  container.appendChild(
    filterChip(view, {
      testId: "channel-filter-enabled",
      active: view.channelFilter === "enabled",
      label: t("admin.notifications.filter.enabled"),
      onClick: () => view.setChannelFilter("enabled"),
    }),
  );
  container.appendChild(countLine(tn("admin.notifications.count", visibleChannels(view).length)));
}

function visibleChannels(view) {
  const channels = view.channels || [];
  return view.channelFilter === "enabled"
    ? channels.filter((channel) => channel.isEnabled)
    : channels;
}

export function renderCatalogList(view, rows) {
  if (view.section === "models") {
    if (view.modelView === "providers") renderProviderRows(view, rows);
    else renderModelRows(view, rows);
    return;
  }
  if (view.section === "secrets") {
    renderSecretRows(view, rows);
    return;
  }
  renderChannelRows(view, rows);
}

function scopeChip(workspaceId) {
  return chip(
    workspaceId ? t("admin.models.scopeWorkspace") : t("admin.models.scopeGlobal"),
  );
}

function renderProviderRows(view, rows) {
  if (view.providers.length === 0) {
    rows.appendChild(listState("empty", { title: t("admin.models.providers.empty") }));
    return;
  }
  for (const provider of view.providers) {
    const chips = [
      scopeChip(provider.workspaceId),
      chip(providerTypeLabel(provider.providerType)),
      enabledChip(provider.isEnabled),
    ];
    if (provider.secretId) {
      chips.push(chip(t("admin.models.secretRef", { id: shortID(provider.secretId, 8) })));
    }
    rows.appendChild(
      rowButton(view, "provider-row", provider.id, () => view.select(provider.id), [
        rowHead(provider.name || shortID(provider.id, 10), chips),
        rowMeta([
          provider.baseUrl || t("admin.models.deviceEndpoint"),
          provider.extraHeadersJson && provider.extraHeadersJson !== "{}"
            ? t("admin.models.headers")
            : "",
          formatTime(provider.updatedAt || provider.createdAt),
        ]),
      ]),
    );
  }
}

function providerName(view, providerId) {
  const provider = (view.providers || []).find((item) => item.id === providerId);
  return provider?.name || shortID(providerId, 10);
}

function renderModelRows(view, rows) {
  if (view.models.length === 0) {
    rows.appendChild(listState("empty", { title: t("admin.models.modelsEmpty") }));
    return;
  }
  for (const model of view.models) {
    rows.appendChild(
      rowButton(view, "model-row", model.id, () => view.select(model.id), [
        rowHead(model.displayName || model.modelCode || shortID(model.id, 10), [
          scopeChip(model.workspaceId),
          chip(providerName(view, model.providerId)),
          enabledChip(model.isEnabled),
        ]),
        rowMeta([
          model.modelCode,
          `${t("admin.models.context")} ${model.contextWindow}`,
          `${t("admin.models.maxOutput")} ${model.maxOutputTokens}`,
          t("admin.models.pricingValue", {
            input: model.pricing.inputUsd || "0",
            output: model.pricing.outputUsd || "0",
          }),
        ]),
      ]),
    );
  }
}

function renderSecretRows(view, rows) {
  if (view.secretScope === "global" && !canWriteGlobalSecrets(view)) {
    rows.appendChild(
      listState("permission", {
        title: t("admin.readonly.title"),
        desc: t("admin.secrets.globalOnly"),
      }),
    );
    return;
  }
  if (view.secrets.length === 0) {
    rows.appendChild(listState("empty", { title: t("admin.secrets.empty") }));
    return;
  }
  for (const secret of view.secrets) {
    const global = !secret.workspaceId;
    rows.appendChild(
      rowButton(view, "secret-row", secret.id, () => view.select(secret.id), [
        rowHead(secret.name || shortID(secret.id, 10), [
          chip(global ? t("admin.secrets.filter.global") : t("admin.secrets.filter.workspace")),
          chip(secretTypeLabel(secret.secretType)),
        ]),
        rowMeta([
          `${t("admin.secrets.detail.keyVersion")} ${secret.keyVersion || "—"}`,
          secret.expiresAt ? formatTime(secret.expiresAt) : "",
          formatTime(secret.createdAt),
        ]),
      ]),
    );
  }
}

function renderChannelRows(view, rows) {
  const channels = visibleChannels(view);
  if (channels.length === 0) {
    rows.appendChild(listState("empty", { title: t("admin.notifications.empty") }));
    return;
  }
  for (const channel of channels) {
    rows.appendChild(
      rowButton(view, "channel-row", channel.id, () => view.select(channel.id), [
        rowHead(channel.name || shortID(channel.id, 10), [
          chip(channelTypeLabel(channel.channelType)),
          enabledChip(channel.isEnabled),
        ]),
        rowMeta([
          channel.workspaceId
            ? t("admin.notifications.create.scopeWorkspace")
            : t("admin.notifications.detail.global"),
          formatTime(channel.createdAt),
        ]),
      ]),
    );
  }
}

export function renderCatalogDetail(view, detail) {
  ensureCatalogSelection(view);
  if (view.section === "models") {
    if (view.modelView === "providers") renderProviderDetail(view, detail);
    else renderModelDetail(view, detail);
    return;
  }
  if (view.section === "secrets") {
    renderSecretDetail(view, detail);
    return;
  }
  renderChannelDetail(view, detail);
}

function readonlyNotice(view) {
  return detailState(t("admin.models.readonly"), t("admin.models.readonlyDesc"));
}

function providerEditorButtons(view, provider) {
  if (!canWriteCatalog(view, provider)) return null;
  return el("div", { class: "admin-actions" }, [
    el("button", {
      class: "btn",
      type: "button",
      text: t("admin.models.edit"),
      attrs: { "data-testid": "provider-edit" },
      onClick: () => openProviderDialog(view, provider),
    }),
    el("button", {
      class: "btn btn--danger-ghost",
      type: "button",
      text: t("admin.models.delete"),
      attrs: { "data-testid": "provider-delete" },
      onClick: () => confirmDeleteProvider(view, provider),
    }),
  ]);
}

function renderProviderDetail(view, detail) {
  const provider = view.providers.find((item) => item.id === view.selectedId);
  if (!provider) {
    if (!canWriteCatalog(view)) detail.appendChild(readonlyNotice(view));
    detail.appendChild(
      detailState(t("admin.empty.detailTitle"), t("admin.models.providers.selectFirst")),
    );
    return;
  }
  if (!canWriteCatalog(view, provider)) detail.appendChild(readonlyNotice(view));
  detail.appendChild(
    el("div", { class: "admin-detail-head" }, [
      el("h2", { class: "admin-detail-title", text: provider.name || shortID(provider.id, 10) }),
      scopeChip(provider.workspaceId),
      chip(providerTypeLabel(provider.providerType)),
      enabledChip(provider.isEnabled),
    ]),
  );
  detail.appendChild(
    el("div", { class: "admin-facts" }, [
      fact(t("admin.models.detail.id"), provider.id, "provider-id"),
      fact(
        t("admin.models.form.scope"),
        provider.workspaceId ? t("admin.models.scopeWorkspace") : t("admin.models.scopeGlobal"),
      ),
      fact(t("admin.models.type"), providerTypeLabel(provider.providerType)),
      fact(
        t("admin.models.form.baseUrl"),
        provider.baseUrl || "—",
        "provider-base-url-value",
      ),
      fact(t("admin.models.deviceEndpoint"), provider.deviceEndpointId || "—"),
      fact(
        t("admin.models.detail.secret"),
        provider.secretId
          ? t("admin.models.secretRef", { id: shortID(provider.secretId, 10) })
          : t("admin.models.secretNone"),
        "provider-secret-ref",
      ),
      fact(t("admin.models.detail.updated"), formatTime(provider.updatedAt || provider.createdAt)),
    ]),
  );
  detail.appendChild(
    el("details", { class: "admin-prompt" }, [
      el("summary", { text: t("admin.models.form.headers") }),
      el("pre", { class: "admin-prompt-body", text: provider.extraHeadersJson || "{}" }),
    ]),
  );
  const actions = providerEditorButtons(view, provider);
  if (actions) detail.appendChild(actions);
}

function modelEditorButtons(view, model) {
  if (!canWriteCatalog(view, model)) return null;
  return el("div", { class: "admin-actions" }, [
    el("button", {
      class: "btn",
      type: "button",
      text: t("admin.models.edit"),
      attrs: { "data-testid": "model-edit" },
      onClick: () => openModelDialog(view, model),
    }),
    el("button", {
      class: "btn btn--danger-ghost",
      type: "button",
      text: t("admin.models.delete"),
      attrs: { "data-testid": "model-delete" },
      onClick: () => confirmDeleteModel(view, model),
    }),
  ]);
}

function renderModelDetail(view, detail) {
  const model = view.models.find((item) => item.id === view.selectedId);
  if (!model) {
    if (!canWriteCatalog(view)) detail.appendChild(readonlyNotice(view));
    detail.appendChild(
      detailState(t("admin.empty.detailTitle"), t("admin.models.models.selectFirst")),
    );
    return;
  }
  if (!canWriteCatalog(view, model)) detail.appendChild(readonlyNotice(view));
  detail.appendChild(
    el("div", { class: "admin-detail-head" }, [
      el("h2", {
        class: "admin-detail-title",
        text: model.displayName || model.modelCode || shortID(model.id, 10),
      }),
      scopeChip(model.workspaceId),
      chip(providerName(view, model.providerId)),
      enabledChip(model.isEnabled),
    ]),
  );
  detail.appendChild(
    el("div", { class: "admin-facts" }, [
      fact(t("admin.models.detail.id"), model.id, "model-id"),
      fact(
        t("admin.models.form.scope"),
        model.workspaceId ? t("admin.models.scopeWorkspace") : t("admin.models.scopeGlobal"),
      ),
      fact(t("admin.models.modelCode"), model.modelCode, "model-code-value"),
      fact(t("admin.models.modelProvider"), providerName(view, model.providerId)),
      fact(t("admin.models.contextWindow"), String(model.contextWindow)),
      fact(t("admin.models.maxOutputTokens"), String(model.maxOutputTokens)),
      fact(
        t("admin.models.pricing"),
        t("admin.models.pricingValue", {
          input: model.pricing.inputUsd || "0",
          output: model.pricing.outputUsd || "0",
        }),
        "model-pricing-value",
      ),
    ]),
  );
  detail.appendChild(
    el("details", { class: "admin-prompt" }, [
      el("summary", { text: t("admin.models.capabilities") }),
      el("pre", { class: "admin-prompt-body", text: model.capabilitiesJson || "{}" }),
    ]),
  );
  const actions = modelEditorButtons(view, model);
  if (actions) detail.appendChild(actions);
}

function renderSecretDetail(view, detail) {
  const secret = view.secrets.find((item) => item.id === view.selectedId);
  if (!secret) {
    detail.appendChild(
      detailState(t("admin.empty.detailTitle"), t("admin.secrets.selectFirst")),
    );
    return;
  }
  const global = !secret.workspaceId;
  detail.appendChild(
    el("div", { class: "admin-detail-head" }, [
      el("h2", { class: "admin-detail-title", text: secret.name || shortID(secret.id, 10) }),
      chip(global ? t("admin.secrets.filter.global") : t("admin.secrets.filter.workspace")),
      chip(secretTypeLabel(secret.secretType)),
    ]),
  );
  detail.appendChild(
    el("div", { class: "admin-facts" }, [
      fact(t("admin.secrets.detail.id"), secret.id, "secret-id"),
      fact(t("admin.secrets.detail.type"), secretTypeLabel(secret.secretType)),
      fact(t("admin.secrets.detail.keyVersion"), secret.keyVersion || "—", "secret-key-version"),
      fact(t("admin.secrets.detail.expires"), secret.expiresAt ? formatTime(secret.expiresAt) : "—"),
      fact(t("admin.secrets.detail.created"), formatTime(secret.createdAt)),
      fact(t("admin.secrets.detail.updated"), formatTime(secret.updatedAt)),
    ]),
  );
  if (canWriteSecret(view, global ? "global" : "workspace")) {
    detail.appendChild(
      el("div", { class: "admin-actions" }, [
        el("button", {
          class: "btn btn--danger-ghost",
          type: "button",
          text: t("admin.secrets.delete"),
          attrs: { "data-testid": "secret-delete" },
          onClick: () => confirmDeleteSecret(view, secret),
        }),
      ]),
    );
  }
}

function renderChannelDetail(view, detail) {
  const channel = view.channels.find((item) => item.id === view.selectedId);
  if (!channel) {
    detail.appendChild(
      detailState(t("admin.empty.detailTitle"), t("admin.notifications.selectFirst")),
    );
    return;
  }
  const global = !channel.workspaceId;
  detail.appendChild(
    el("div", { class: "admin-detail-head" }, [
      el("h2", { class: "admin-detail-title", text: channel.name || shortID(channel.id, 10) }),
      chip(channelTypeLabel(channel.channelType)),
      enabledChip(channel.isEnabled),
    ]),
  );
  detail.appendChild(
    el("div", { class: "admin-facts" }, [
      fact(t("admin.notifications.detail.id"), channel.id, "channel-id"),
      fact(t("admin.notifications.detail.type"), channelTypeLabel(channel.channelType)),
      fact(
        t("admin.notifications.detail.scope"),
        global ? t("admin.notifications.detail.global") : t("admin.notifications.create.scopeWorkspace"),
      ),
      fact(t("admin.notifications.detail.device"), channel.deviceId || "—"),
      fact(
        t("admin.notifications.detail.secret"),
        channel.secretId ? t("admin.models.secretRef", { id: shortID(channel.secretId, 10) }) : t("admin.models.secretNone"),
      ),
      fact(t("admin.notifications.detail.created"), formatTime(channel.createdAt)),
    ]),
  );
  detail.appendChild(el("h3", { class: "admin-section-title", text: t("admin.notifications.detail.config") }));
  detail.appendChild(
    el("pre", {
      class: "admin-prompt-body",
      text: channel.configJson || "{}",
      attrs: { "data-testid": "channel-config-value" },
    }),
  );

  if (!canManageChannels(view)) return;

  const error = errorLine("channel-detail-error");
  const title = textInput("channel-test-title", "");
  const body = textInput("channel-test-body", "");
  const result = el("p", {
    class: "set-note",
    attrs: { "data-testid": "channel-test-result", role: "status" },
  });
  const cached = view.channelTest && view.channelTest.channelId === channel.id ? view.channelTest : null;
  if (cached) {
    result.textContent = cached.delivered
      ? t("admin.notifications.test.delivered")
      : `${t("admin.notifications.test.failed")} ${cached.error || ""}`.trim();
    result.hidden = false;
  } else {
    result.hidden = true;
  }
  const send = el("button", {
    class: "btn btn--primary",
    type: "button",
    text: t("admin.notifications.test.send"),
    attrs: { "data-testid": "channel-test" },
    onClick: async (event) => {
      const button = event.currentTarget;
      button.disabled = true;
      error.textContent = "";
      error.hidden = true;
      result.hidden = true;
      try {
        const outcome = await sendChannelTest(view, channel, {
          title: title.value,
          body: body.value,
        });
        result.textContent = outcome.delivered
          ? t("admin.notifications.test.delivered")
          : `${t("admin.notifications.test.failed")} ${outcome.errorMessage || ""}`.trim();
        result.hidden = false;
      } catch (err) {
        inlineError(error, err);
      } finally {
        button.disabled = false;
      }
    },
  });

  detail.appendChild(
    el("div", { class: "admin-form" }, [
      el("h3", { class: "admin-section-title", text: t("admin.notifications.test.title") }),
      fieldInput(t("admin.notifications.test.titleField"), title),
      fieldInput(t("admin.notifications.test.bodyField"), body),
      error,
      el("div", { class: "admin-actions" }, [
        send,
        el("button", {
          class: "btn btn--danger-ghost",
          type: "button",
          text: t("admin.notifications.delete"),
          attrs: { "data-testid": "channel-delete" },
          onClick: () => confirmDeleteChannel(view, channel),
        }),
      ]),
      result,
    ]),
  );
}
