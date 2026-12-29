const VAR_PATTERN = /\{\{([^{}]+)\}\}/g;

/**
 * 展开文本中的 `{{var}}` 变量引用，语义与 `backend/script.go` 的 `expandVars` 一致：
 * - 变量名去首尾空白（`{{ foo }}` 等价于 `{{foo}}`）；
 * - 仅替换 `vars` 自有属性（避免命中 `toString`、`constructor` 等原型键）；
 * - 空串 `""` 正常替换为空串，未定义变量原样保留；
 * - 使用回调单遍替换：不递归展开，且变量值里的 `$&`/`$$`/`$1` 等字符不会被误解析。
 */
export function expandVars(text: string, vars: Readonly<Record<string, string>>): string {
  if (!text.includes("{{") || Object.keys(vars).length === 0) return text;
  return text.replace(VAR_PATTERN, (match, rawName: string) => {
    const name = rawName.trim();
    if (name === "" || !Object.prototype.hasOwnProperty.call(vars, name)) return match;
    const value = vars[name];
    return value === undefined ? match : value;
  });
}

export interface VarRefsSummary {
  resolved: string[];
  missing: string[];
}

/**
 * 扫描文本中的 `{{var}}` 引用，按首次出现顺序去重并分类为已解析 / 未定义。
 */
export function inspectVarRefs(text: string, vars: Readonly<Record<string, string>>): VarRefsSummary {
  const resolved: string[] = [];
  const missing: string[] = [];
  if (!text.includes("{{")) return { resolved, missing };

  const seen = new Set<string>();
  for (const match of text.matchAll(VAR_PATTERN)) {
    const rawName = match[1];
    if (rawName === undefined) continue;
    const name = rawName.trim();
    if (name === "" || seen.has(name)) continue;
    seen.add(name);
    if (Object.prototype.hasOwnProperty.call(vars, name) && vars[name] !== undefined) {
      resolved.push(name);
    } else {
      missing.push(name);
    }
  }
  return { resolved, missing };
}
