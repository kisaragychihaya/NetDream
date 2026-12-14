/**
 * 首次运行的身份对话框：本机还没建立身份时（`IdentityService.get()` 的
 * status 为 "unset"）在启动后弹出，说明用途并要求二选一——填邮箱建立，或留空
 * 让后端生成随机身份。
 *
 * 单例且**不可绕过**：Esc 与点遮罩都不关闭（信任弹窗那种「按一下就跳过」的
 * 默认行为在这里等于把用户推给一个随机身份，没有提示也没有记录）。要么填邮箱
 * 点「确定」，要么点「跳过」，两条路都会真的调用 Setup 建立身份。
 *
 * 失败留在框里显示原因（错误条在遮罩后面看不见），关掉框之前不继续。文案走
 * 词典键，开着时切语言跟着换。
 */

import { onLangChange, t } from "../i18n";
import { IdentityService, type IdentityInfo } from "../mygo";

export interface FirstRunDialogHandlers {
  /** 身份已就绪（刚建立或本来就有），参数是后端返回的身份。 */
  ready: (identity: IdentityInfo) => void;
}

export interface FirstRunDialog {
  /** 打开对话框；已经打开时忽略新的触发。 */
  open: () => void;
  /** 对话框是否正在显示。 */
  isOpen: () => boolean;
}

export function mountFirstRunDialog(handlers: FirstRunDialogHandlers): FirstRunDialog {
  const overlay = document.createElement("div");
  overlay.className = "close-confirm";
  overlay.hidden = true;

  const card = document.createElement("div");
  card.className = "close-confirm-card";
  card.setAttribute("role", "dialog");
  card.setAttribute("aria-modal", "true");
  card.setAttribute("aria-labelledby", "first-run-title");

  const title = document.createElement("h2");
  title.className = "close-confirm-title";
  title.id = "first-run-title";

  const note = document.createElement("p");
  note.className = "close-confirm-note";

  const field = document.createElement("label");
  field.className = "close-confirm-field";
  const fieldLabel = document.createElement("span");
  const emailInput = document.createElement("input");
  emailInput.type = "email";
  emailInput.autocomplete = "off";
  emailInput.spellcheck = false;
  field.append(fieldLabel, emailInput);

  const usePassphraseRow = document.createElement("label");
  usePassphraseRow.className = "save-options-check first-run-passphrase-toggle";
  const usePassphraseInput = document.createElement("input");
  usePassphraseInput.type = "checkbox";
  const usePassphraseLabel = document.createElement("span");
  usePassphraseRow.append(usePassphraseInput, usePassphraseLabel);

  const passphraseGroup = document.createElement("div");
  passphraseGroup.className = "first-run-passphrase-group";
  passphraseGroup.hidden = true;

  const passphraseField = document.createElement("label");
  passphraseField.className = "close-confirm-field";
  const passphraseLabel = document.createElement("span");
  const passphraseInput = document.createElement("input");
  passphraseInput.type = "password";
  passphraseInput.autocomplete = "new-password";
  passphraseInput.spellcheck = false;
  passphraseField.append(passphraseLabel, passphraseInput);

  const confirmField = document.createElement("label");
  confirmField.className = "close-confirm-field";
  const confirmLabel = document.createElement("span");
  const confirmInput = document.createElement("input");
  confirmInput.type = "password";
  confirmInput.autocomplete = "new-password";
  confirmInput.spellcheck = false;
  confirmField.append(confirmLabel, confirmInput);

  const passphraseHint = document.createElement("p");
  passphraseHint.className = "close-confirm-hint";

  passphraseGroup.append(passphraseField, confirmField, passphraseHint);

  const error = document.createElement("p");
  error.className = "close-confirm-error";
  error.hidden = true;

  const actions = document.createElement("div");
  actions.className = "close-confirm-actions";

  const makeButton = (primary = false): HTMLButtonElement => {
    const button = document.createElement("button");
    button.type = "button";
    button.className = primary ? "close-confirm-btn primary" : "close-confirm-btn";
    actions.append(button);
    return button;
  };

  const skipButton = makeButton();
  const confirmButton = makeButton(true);

  card.append(title, note, field, usePassphraseRow, passphraseGroup, error, actions);
  overlay.append(card);
  document.body.append(overlay);

  let shown = false;
  let busy = false;

  const applyLabels = (): void => {
    title.textContent = t("dialog.firstRunTitle");
    note.textContent = t("dialog.firstRunNote");
    fieldLabel.textContent = t("dialog.firstRunEmailLabel");
    emailInput.placeholder = t("dialog.firstRunEmailPlaceholder");
    usePassphraseLabel.textContent = t("dialog.firstRunUsePassphrase");
    passphraseLabel.textContent = t("dialog.passphraseLabel");
    passphraseInput.placeholder = t("dialog.passphrasePlaceholder");
    confirmLabel.textContent = t("dialog.passphraseConfirmLabel");
    confirmInput.placeholder = t("dialog.passphraseConfirmPlaceholder");
    passphraseHint.textContent = t("dialog.firstRunPassphraseHint");
    skipButton.textContent = t("dialog.firstRunSkip");
    confirmButton.textContent = busy ? t("dialog.firstRunWorking") : t("dialog.firstRunConfirm");
  };

  const syncPassphraseMode = (): void => {
    passphraseGroup.hidden = !usePassphraseInput.checked;
  };

  const setBusy = (next: boolean): void => {
    busy = next;
    emailInput.disabled = next;
    usePassphraseInput.disabled = next;
    passphraseInput.disabled = next;
    confirmInput.disabled = next;
    skipButton.disabled = next;
    confirmButton.disabled = next;
    confirmButton.textContent = next ? t("dialog.firstRunWorking") : t("dialog.firstRunConfirm");
  };

  const showError = (message: string): void => {
    error.textContent = message;
    error.hidden = false;
  };

  const clearError = (): void => {
    error.hidden = true;
    error.textContent = "";
  };

  // 点遮罩不关闭：首次运行必须明确二选一（见文件头）。Esc 也不注册处理器。
  const hide = (): void => {
    shown = false;
    passphraseInput.value = "";
    confirmInput.value = "";
    overlay.hidden = true;
  };

  const setup = (email: string): void => {
    if (busy) return;
    clearError();
    let passphrase = "";
    if (usePassphraseInput.checked) {
      passphrase = passphraseInput.value;
      if (passphrase === "") {
        showError(t("dialog.passphraseEmpty"));
        passphraseInput.focus();
        return;
      }
      if (passphrase !== confirmInput.value) {
        showError(t("dialog.passphraseMismatch"));
        confirmInput.focus();
        return;
      }
    }
    setBusy(true);
    void (async () => {
      try {
        const identity = await IdentityService.setup(email, passphrase);
        setBusy(false);
        hide();
        handlers.ready(identity);
      } catch (cause) {
        setBusy(false);
        const message = cause instanceof Error ? cause.message : String(cause);
        // 当前平台无可用系统凭证库时，自动展开主口令输入以便用户继续完成初始化。
        if (!usePassphraseInput.checked && message.includes("系统凭证库")) {
          usePassphraseInput.checked = true;
          syncPassphraseMode();
          passphraseInput.focus();
        }
        showError(message);
      }
    })();
  };

  usePassphraseInput.addEventListener("change", () => {
    clearError();
    syncPassphraseMode();
    if (usePassphraseInput.checked) passphraseInput.focus();
  });
  skipButton.addEventListener("click", () => setup(""));
  confirmButton.addEventListener("click", () => setup(emailInput.value.trim()));
  for (const input of [emailInput, passphraseInput, confirmInput]) {
    input.addEventListener("keydown", (event) => {
      if (event.key !== "Enter") return;
      event.preventDefault();
      setup(emailInput.value.trim());
    });
  }

  // 对话框开着时切语言：标题、说明、占位与按钮文案跟着换（已填的邮箱与口令保留）。
  onLangChange(() => {
    if (!shown) return;
    applyLabels();
  });

  return {
    open: () => {
      if (shown) return;
      clearError();
      usePassphraseInput.checked = false;
      passphraseInput.value = "";
      confirmInput.value = "";
      syncPassphraseMode();
      setBusy(false);
      applyLabels();
      shown = true;
      overlay.hidden = false;
      emailInput.focus();
    },
    isOpen: () => shown,
  };
}
