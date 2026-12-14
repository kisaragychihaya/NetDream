/**
 * 本机身份主口令弹窗：承担四种需要输入口令的交互——
 * 1. unlock：启动后、保存前、或设置页按「解锁」输入口令解锁进程内私钥；
 * 2. setPassphrase：从系统凭证库（或旧明文）切换到主口令保护；
 * 3. changePassphrase：核对旧口令后更换主口令；
 * 4. useKeyring：核对当前主口令后切回系统凭证库保护。
 *
 * 使用 `.close-confirm.stacked` 叠在设置弹层（200 层级）上方；Esc 捕获拦截，
 * 只关闭当前口令弹窗，不连带关掉背后的设置窗口。
 */

import { onLangChange, t } from "../i18n";
import { IdentityService, type IdentityInfo } from "../mygo";

type DialogMode =
  | { kind: "unlock"; identity: IdentityInfo }
  | { kind: "setPassphrase" }
  | { kind: "changePassphrase" }
  | { kind: "useKeyring" };

export interface PassphraseDialog {
  /** 请求用户输入主口令解锁；取消或稍后解锁返回 null。 */
  unlock: (identity: IdentityInfo) => Promise<IdentityInfo | null>;
  /** 为当前身份设置主口令保护；取消返回 null。 */
  setPassphrase: () => Promise<IdentityInfo | null>;
  /** 更换现有主口令；取消返回 null。 */
  changePassphrase: () => Promise<IdentityInfo | null>;
  /** 验证当前口令后切回系统凭证库保护；取消返回 null。 */
  useKeyring: () => Promise<IdentityInfo | null>;
  /** 弹窗是否正在显示。 */
  isOpen: () => boolean;
}

const FINGERPRINT_PREVIEW_LEN = 16;

function messageOf(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

export function mountPassphraseDialog(): PassphraseDialog {
  const overlay = document.createElement("div");
  overlay.className = "close-confirm stacked";
  overlay.hidden = true;

  const card = document.createElement("div");
  card.className = "close-confirm-card";
  card.setAttribute("role", "dialog");
  card.setAttribute("aria-modal", "true");
  card.setAttribute("aria-labelledby", "passphrase-dialog-title");

  const title = document.createElement("h2");
  title.className = "close-confirm-title";
  title.id = "passphrase-dialog-title";

  const note = document.createElement("p");
  note.className = "close-confirm-note";

  const makeField = (autocomplete: AutoFill): {
    wrap: HTMLLabelElement;
    label: HTMLSpanElement;
    input: HTMLInputElement;
  } => {
    const wrap = document.createElement("label");
    wrap.className = "close-confirm-field";
    const label = document.createElement("span");
    const input = document.createElement("input");
    input.type = "password";
    input.autocomplete = autocomplete;
    input.spellcheck = false;
    wrap.append(label, input);
    return { wrap, label, input };
  };

  const currentField = makeField("current-password");
  const nextField = makeField("new-password");
  const confirmField = makeField("new-password");

  const error = document.createElement("p");
  error.className = "close-confirm-error";
  error.hidden = true;

  const actions = document.createElement("div");
  actions.className = "close-confirm-actions";

  const cancelButton = document.createElement("button");
  cancelButton.type = "button";
  cancelButton.className = "close-confirm-btn";

  const confirmButton = document.createElement("button");
  confirmButton.type = "button";
  confirmButton.className = "close-confirm-btn primary";

  actions.append(cancelButton, confirmButton);
  card.append(title, note, currentField.wrap, nextField.wrap, confirmField.wrap, error, actions);
  overlay.append(card);
  document.body.append(overlay);

  let mode: DialogMode | null = null;
  let busy = false;
  let settle: ((result: IdentityInfo | null) => void) | null = null;

  const showError = (message: string): void => {
    error.textContent = message;
    error.hidden = false;
  };

  const clearError = (): void => {
    error.hidden = true;
    error.textContent = "";
  };

  const applyModeLabels = (): void => {
    if (mode === null) return;
    currentField.wrap.hidden = true;
    nextField.wrap.hidden = true;
    confirmField.wrap.hidden = true;

    switch (mode.kind) {
      case "unlock": {
        const displayName = mode.identity.email !== "" ? mode.identity.email : mode.identity.id;
        title.textContent = t("dialog.unlockTitle");
        note.textContent = t("dialog.unlockNote", {
          name: displayName,
          fingerprint: mode.identity.fingerprint.slice(0, FINGERPRINT_PREVIEW_LEN),
        });
        currentField.wrap.hidden = false;
        currentField.label.textContent = t("dialog.passphraseLabel");
        currentField.input.placeholder = t("dialog.passphrasePlaceholder");
        cancelButton.textContent = t("dialog.unlockLater");
        confirmButton.textContent = busy ? t("dialog.unlockWorking") : t("dialog.unlockConfirm");
        break;
      }
      case "setPassphrase":
        title.textContent = t("dialog.setPassphraseTitle");
        note.textContent = t("dialog.setPassphraseNote");
        nextField.wrap.hidden = false;
        nextField.label.textContent = t("dialog.passphraseLabel");
        nextField.input.placeholder = t("dialog.passphrasePlaceholder");
        confirmField.wrap.hidden = false;
        confirmField.label.textContent = t("dialog.passphraseConfirmLabel");
        confirmField.input.placeholder = t("dialog.passphraseConfirmPlaceholder");
        cancelButton.textContent = t("dialog.cancel");
        confirmButton.textContent = busy ? t("dialog.passphraseSaving") : t("dialog.passphraseConfirmBtn");
        break;
      case "changePassphrase":
        title.textContent = t("dialog.changePassphraseTitle");
        note.textContent = t("dialog.changePassphraseNote");
        currentField.wrap.hidden = false;
        currentField.label.textContent = t("dialog.passphraseCurrentLabel");
        currentField.input.placeholder = t("dialog.passphraseCurrentPlaceholder");
        nextField.wrap.hidden = false;
        nextField.label.textContent = t("dialog.passphraseNewLabel");
        nextField.input.placeholder = t("dialog.passphraseNewPlaceholder");
        confirmField.wrap.hidden = false;
        confirmField.label.textContent = t("dialog.passphraseConfirmLabel");
        confirmField.input.placeholder = t("dialog.passphraseConfirmPlaceholder");
        cancelButton.textContent = t("dialog.cancel");
        confirmButton.textContent = busy ? t("dialog.passphraseSaving") : t("dialog.passphraseConfirmBtn");
        break;
      case "useKeyring":
        title.textContent = t("dialog.useKeyringTitle");
        note.textContent = t("dialog.useKeyringNote");
        currentField.wrap.hidden = false;
        currentField.label.textContent = t("dialog.passphraseCurrentLabel");
        currentField.input.placeholder = t("dialog.passphraseCurrentPlaceholder");
        cancelButton.textContent = t("dialog.cancel");
        confirmButton.textContent = busy ? t("dialog.passphraseSaving") : t("dialog.passphraseConfirmBtn");
        break;
    }
  };

  const setBusy = (next: boolean): void => {
    busy = next;
    currentField.input.disabled = next;
    nextField.input.disabled = next;
    confirmField.input.disabled = next;
    cancelButton.disabled = next;
    confirmButton.disabled = next;
    applyModeLabels();
  };

  const finish = (result: IdentityInfo | null): void => {
    const done = settle;
    settle = null;
    mode = null;
    busy = false;
    currentField.input.value = "";
    nextField.input.value = "";
    confirmField.input.value = "";
    overlay.hidden = true;
    done?.(result);
  };

  const cancel = (): void => {
    if (mode === null || busy) return;
    finish(null);
  };

  const submit = (): void => {
    if (mode === null || busy) return;
    const activeMode = mode;
    clearError();

    const current = currentField.input.value;
    const next = nextField.input.value;
    const confirm = confirmField.input.value;

    if (activeMode.kind === "unlock") {
      if (current === "") {
        showError(t("dialog.passphraseEmpty"));
        currentField.input.focus();
        return;
      }
    } else if (activeMode.kind === "changePassphrase" || activeMode.kind === "useKeyring") {
      if (current === "") {
        showError(t("dialog.passphraseCurrentEmpty"));
        currentField.input.focus();
        return;
      }
    }

    if (activeMode.kind === "setPassphrase" || activeMode.kind === "changePassphrase") {
      if (next === "") {
        showError(t("dialog.passphraseEmpty"));
        nextField.input.focus();
        return;
      }
      if (next !== confirm) {
        showError(t("dialog.passphraseMismatch"));
        confirmField.input.focus();
        return;
      }
    }

    setBusy(true);
    void (async () => {
      try {
        let info: IdentityInfo;
        switch (activeMode.kind) {
          case "unlock":
            info = await IdentityService.unlock(current);
            break;
          case "setPassphrase":
            info = await IdentityService.setPassphrase("", next);
            break;
          case "changePassphrase":
            info = await IdentityService.setPassphrase(current, next);
            break;
          case "useKeyring":
            info = await IdentityService.useKeyring(current);
            break;
        }
        setBusy(false);
        finish(info);
      } catch (cause) {
        setBusy(false);
        showError(messageOf(cause));
        if (!currentField.wrap.hidden) currentField.input.focus();
        else nextField.input.focus();
      }
    })();
  };

  overlay.addEventListener("mousedown", (event) => {
    if (event.target === overlay) cancel();
  });
  // 捕获阶段抢先消费 Esc，避免连带把背后的设置弹窗一起关掉。
  document.addEventListener(
    "keydown",
    (event) => {
      if (event.key !== "Escape" || mode === null) return;
      event.preventDefault();
      event.stopImmediatePropagation();
      cancel();
    },
    true,
  );

  cancelButton.addEventListener("click", () => cancel());
  confirmButton.addEventListener("click", () => submit());

  for (const input of [currentField.input, nextField.input, confirmField.input]) {
    input.addEventListener("keydown", (event) => {
      if (event.key !== "Enter") return;
      event.preventDefault();
      submit();
    });
  }

  onLangChange(() => {
    if (mode !== null) applyModeLabels();
  });

  const openMode = (nextMode: DialogMode): Promise<IdentityInfo | null> => {
    if (mode !== null) return Promise.resolve(null);
    mode = nextMode;
    clearError();
    currentField.input.value = "";
    nextField.input.value = "";
    confirmField.input.value = "";
    setBusy(false);
    applyModeLabels();
    overlay.hidden = false;
    if (!currentField.wrap.hidden) currentField.input.focus();
    else nextField.input.focus();
    return new Promise<IdentityInfo | null>((resolve) => {
      settle = resolve;
    });
  };

  return {
    unlock: (identity) => openMode({ kind: "unlock", identity }),
    setPassphrase: () => openMode({ kind: "setPassphrase" }),
    changePassphrase: () => openMode({ kind: "changePassphrase" }),
    useKeyring: () => openMode({ kind: "useKeyring" }),
    isOpen: () => mode !== null,
  };
}
