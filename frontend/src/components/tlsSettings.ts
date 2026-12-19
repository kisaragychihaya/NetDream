import { t } from "../i18n";
import { RequestService } from "../mygo";
import { getRequest, updateRequest } from "../state";

export type SettingsTextTrack = (node: HTMLElement, key: string, attribute?: "placeholder") => void;

function el<K extends keyof HTMLElementTagNameMap>(
  tag: K,
  className?: string,
  textContent?: string,
): HTMLElementTagNameMap[K] {
  const node = document.createElement(tag);
  if (className !== undefined) node.className = className;
  if (textContent !== undefined) node.textContent = textContent;
  return node;
}

/**
 * 请求级 TLS 设置：跳过证书校验、ServerName 覆盖、自定义 CA 证书路径。
 * 挂在 HTTP 与 WebSocket/Socket.IO 的设置页里，值都存在请求态里；
 * 零值保持系统根证书与默认主机名校验。
 */
export function mountTLSSettings(host: HTMLElement, track: SettingsTextTrack): void {
  const fieldOf = (labelKey: string, control: HTMLElement): HTMLElement => {
    const field = el("label", "field");
    const label = el("span", "tls-setting-label");
    track(label, labelKey);
    field.append(label, control);
    return field;
  };

  const skipLabel = el("label", "tls-check");
  const skipBox = document.createElement("input");
  skipBox.type = "checkbox";
  skipBox.checked = getRequest().tlsSkipVerify;
  const skipText = el("span");
  track(skipText, "tls.skipVerify");
  skipLabel.append(skipBox, skipText);
  skipBox.addEventListener("change", () => {
    updateRequest((state) => {
      state.tlsSkipVerify = skipBox.checked;
    });
  });

  const serverName = document.createElement("input");
  serverName.type = "text";
  serverName.className = "tls-server-name";
  serverName.spellcheck = false;
  serverName.autocomplete = "off";
  serverName.value = getRequest().tlsServerName;
  track(serverName, "tls.serverNamePlaceholder", "placeholder");
  serverName.addEventListener("input", () => {
    updateRequest((state) => {
      state.tlsServerName = serverName.value;
    });
  });

  const caFile = document.createElement("input");
  caFile.type = "text";
  caFile.className = "tls-ca-file";
  caFile.spellcheck = false;
  caFile.autocomplete = "off";
  caFile.value = getRequest().tlsCAFile;
  track(caFile, "tls.caFilePlaceholder", "placeholder");
  caFile.addEventListener("input", () => {
    updateRequest((state) => {
      state.tlsCAFile = caFile.value;
    });
  });

  const caPick = el("button", "tls-ca-pick");
  caPick.type = "button";
  track(caPick, "tls.caFilePick");
  const caError = el("p", "tls-error");
  caError.hidden = true;
  caPick.addEventListener("click", () => {
    void RequestService.pickCACert()
      .then((path) => {
        if (path === "") return;
        caFile.value = path;
        updateRequest((state) => {
          state.tlsCAFile = path;
        });
        caError.hidden = true;
      })
      .catch((error: unknown) => {
        caError.textContent = t("tls.caFilePickFailed", {
          error: error instanceof Error ? error.message : String(error),
        });
        caError.hidden = false;
      });
  });

  const caRow = el("div", "tls-ca-row");
  caRow.append(caFile, caPick);

  const hint = el("p", "hint");
  track(hint, "tls.hint");

  host.append(
    skipLabel,
    fieldOf("tls.serverNameLabel", serverName),
    fieldOf("tls.caFileLabel", caRow),
    caError,
    hint,
  );
}
