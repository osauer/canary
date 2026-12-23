// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

import { handleAttentionContextChange } from "./alert-inbox.js";
import { refreshEdge } from "./edge.js";
import { renderRulesCard, renderStressDetail, renderRegimePanel } from "./stress.js";
import { renderOpportunitiesPanel, renderOpportunitiesTimestamp } from "./opportunities.js";
import { setPortfolioExpansion } from "./portfolio.js";
import { renderProtectionDerisk, renderProtectionPanel, renderProtectionTimestamp } from "./protection.js";
import { renderAll } from "./render-runtime.js";
import { $ } from "./shared.js";
import { normalizedTab, state } from "./state.js";
import { renderAccountFreshness, renderAccountPanel, renderPositionsFreshness } from "./underlyings.js";

function setupBottomTabs() {
  const tabs = $("bottomTabs");
  if (!tabs) return;
  if (tabs.dataset.bound !== "true") {
    const activate = (event) => {
      const button = event.target.closest("[data-tab]");
      if (!button || !tabs.contains(button)) return;
      if (event.type === "pointerup" && event.pointerType === "mouse") return;
      if (event.type === "click" && Date.now() - Number(tabs.dataset.lastPointerActivation || 0) < 600) return;
      if (event.type === "pointerup") {
        tabs.dataset.lastPointerActivation = String(Date.now());
        event.preventDefault();
      }
      if (button.disabled || button.getAttribute("aria-disabled") === "true") {
        setActiveTab("monitor");
        return;
      }
      setActiveTab(button.dataset.tab || "monitor");
    };
    tabs.addEventListener("click", activate);
    tabs.addEventListener("pointerup", activate);
    tabs.dataset.bound = "true";
  }
  setActiveTab(state.activeTab, { persist: false });
}

function setActiveTab(tab, options = {}) {
  const previous = state.activeTab;
  state.activeTab = normalizedTab(tab);
  if (options.persist !== false) {
    localStorage.setItem("canaryActiveTab", state.activeTab);
  }
  renderTabs();
  if (previous !== state.activeTab) resetViewportScroll();
  handleAttentionContextChange();
  if (state.activeTab === "edge") return refreshEdge();
}

function renderTabs() {
  const active = normalizedTab(state.activeTab);
  if (active !== state.activeTab) {
    state.activeTab = active;
    localStorage.setItem("canaryActiveTab", active);
  }
  for (const panel of document.querySelectorAll("[data-tab-panel]")) {
    panel.hidden = panel.dataset.tabPanel !== active;
  }
  const accountPanel = $("accountPanel");
  if (accountPanel) accountPanel.hidden = active === "settings";
  const settingsButton = $("settingsButton");
  if (settingsButton) {
    settingsButton.classList.toggle("active", active === "settings");
    settingsButton.setAttribute("aria-pressed", String(active === "settings"));
  }
  for (const button of document.querySelectorAll("[data-tab]")) {
    const selected = button.dataset.tab === active;
    button.classList.toggle("active", selected);
    button.setAttribute("aria-selected", String(selected));
  }
}

function setAccountValueVisible(visible) {
  state.accountValueVisible = Boolean(visible);
  localStorage.setItem("canaryAccountValueVisible", String(state.accountValueVisible));
  renderAll();
}

function syncAccountPrivacyState() {
  document.body.dataset.accountValues = state.accountValueVisible ? "visible" : "hidden";
}

function resetViewportScroll() {
  // The Panel Dark shell scrolls inside #appScroll, not the window or the
  // .shell wrapper — resetting only the latter two leaves the real container
  // where it was.
  for (const el of [document.getElementById("appScroll"), document.querySelector(".shell")]) {
    if (el && (el.scrollTop !== 0 || el.scrollLeft !== 0)) {
      el.scrollTo(0, 0);
    }
  }
  if (window.scrollX !== 0 || window.scrollY !== 0) {
    window.scrollTo(0, 0);
  }
}

function ensureRegimeStressExpansion(stress = {}) {
  if (state.detailPreferenceSet || state.regimeStressExpansionInitialized) return;
  state.stressDetailOpen = false;
  state.regimeDetailOpen = false;
  state.regimeStressExpansionInitialized = true;
}


// Regime and stress detail can now open independently (or together) — both
// live inside one shared deck below the split, so opening one no longer
// changes the other's position on the page. See docs/design note in the
// merged-panel spec: the mutual-exclusion this used to enforce existed to
// stop two independently-tall sibling panels from fighting for vertical
// rhythm, and that premise no longer holds once they share one deck.
function setRegimeStressExpansion(which, open) {
  state.detailPreferenceSet = true;
  if (which === "regime") {
    state.regimeDetailOpen = open;
  } else {
    state.stressDetailOpen = open;
  }
  renderRegimePanel(state.snapshot || {});
  renderStressDetail(state.snapshot?.stress || {}, state.snapshot || {});
  if (open) {
    $(which === "regime" ? "regimeDetailPanel" : "stressDetailPanel")?.scrollIntoView({ block: "nearest" });
  }
}

function panelTapIgnored(target) {
  return Boolean(target?.closest?.([
    "button",
    "a",
    "input",
    "select",
    "textarea",
    "label",
    "summary",
    ".detail-panel",
    ".regime-detail-panel",
    ".underlying-book__list-panel",
    ".underlying-bulk-actions",
    ".underlying-action-result",
    ".account-overview-detail",
    ".portfolio-detail-panel",
  ].join(",")));
}

function handlePortfolioPanelTap(event) {
  if (panelTapIgnored(event.target)) return;
  setPortfolioExpansion(!state.portfolioDetailOpen);
}

function handleOpportunitiesPanelTap(event) {
  if (panelTapIgnored(event.target)) return;
  setOpportunitiesExpansion(!state.opportunitiesOpen);
}

function handleAccountPanelTap(event) {
  if (panelTapIgnored(event.target)) return;
  setAccountOverviewExpansion(!state.accountOverviewOpen);
}

function setAccountOverviewExpansion(open) {
  state.accountOverviewOpen = Boolean(open);
  renderAccountPanel(state.snapshot?.account || {}, state.snapshot?.positions || {}, state.snapshot?.stress || {});
}

function setProtectionExpansion(open) {
  state.protectionOpen = Boolean(open);
  renderProtectionPanel(state.snapshot?.proposals || {}, state.snapshot?.auto_trade || {}, state.snapshot?.market_events || {});
}

function setOpportunitiesExpansion(open) {
  state.opportunitiesOpen = Boolean(open);
  renderOpportunitiesPanel(state.snapshot?.opportunities || {});
}


// One sheet primitive for the whole panel: a full-height <dialog> in the
// Panel Dark register. The native modal is the right underlying element —
// it brings focus containment, Escape, the backdrop, and a top layer that
// no tab panel can hide underneath — so a sheet is a styled .app-dialog,
// not a second overlay mechanism.
//
// Opening a sheet also opens the depth surface it seats: the panels below
// already gate their rendering (and, for proposals, their snapshot refresh)
// on those expansion flags, so the sheet's own open state drives them
// rather than a parallel flag that could drift.
function sheetElement(id) {
  const sheet = $(id);
  return sheet && typeof sheet.showModal === "function" ? sheet : null;
}

function setSheetOpen(id, open) {
  const sheet = sheetElement(id);
  if (!sheet) return;
  if (open && !sheet.open) sheet.showModal();
  else if (!open && sheet.open) sheet.close();
}

function setProtectionSheetOpen(open) {
  if (open) setSheetOpen("portfolioTrimSheet", false);
  setProtectionExpansion(open);
  setSheetOpen("protectionSheet", open);
}

function setPortfolioTrimSheetOpen(open) {
  if (open) setProtectionSheetOpen(false);
  renderProtectionDerisk();
  setSheetOpen("portfolioTrimSheet", open);
}

function setRulesSheetOpen(open) {
  state.rulesDetailOpen = Boolean(open);
  renderRulesCard(state.snapshot?.rules);
  setSheetOpen("rulesSheet", open);
}

// renderPanelAges marks a panel stale once its data is old, also when no event
// arrives to redraw it: a phone that lost the connection would otherwise keep
// showing old money as current. It touches the age labels only, so open rows
// and focus stay.
function renderPanelAges(snap = {}) {
  const sources = snap.sources || {};
  renderAccountFreshness(snap.account || {}, sources.account || {});
  for (const id of ["positionsAsOf", "underlyingBookFreshness"]) {
    renderPositionsFreshness($(id), snap.positions || {}, sources.positions || {});
  }
  renderProtectionTimestamp(snap.proposals || {});
  renderOpportunitiesTimestamp(snap.opportunities || {});
}

export { ensureRegimeStressExpansion, handleAccountPanelTap, handleOpportunitiesPanelTap, handlePortfolioPanelTap, panelTapIgnored, renderPanelAges, renderTabs, resetViewportScroll, setAccountOverviewExpansion, setAccountValueVisible, setActiveTab, setOpportunitiesExpansion, setPortfolioTrimSheetOpen, setProtectionExpansion, setProtectionSheetOpen, setRegimeStressExpansion, setRulesSheetOpen, setSheetOpen, setupBottomTabs, sheetElement, syncAccountPrivacyState };
