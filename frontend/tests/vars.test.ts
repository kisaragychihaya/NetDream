import { describe, expect, test } from "bun:test";
import { expandVars, inspectVarRefs } from "../src/vars";

describe("expandVars", () => {
  test("replaces basic variables and repeated references", () => {
    const vars = { host: "api.example.com", version: "v2" };
    expect(expandVars("https://{{host}}/{{version}}/users?h={{host}}", vars)).toBe(
      "https://api.example.com/v2/users?h=api.example.com",
    );
  });

  test("trims whitespace inside braces", () => {
    expect(expandVars("Hello, {{  name  }}!", { name: "NetDream" })).toBe("Hello, NetDream!");
  });

  test("replaces defined empty string values", () => {
    expect(expandVars("prefix-{{empty}}-suffix", { empty: "" })).toBe("prefix--suffix");
  });

  test("leaves undefined variables untouched", () => {
    expect(expandVars("{{known}} / {{missing}}", { known: "ok" })).toBe("ok / {{missing}}");
    expect(expandVars("{{missing}}", {})).toBe("{{missing}}");
  });

  test("does not resolve Object.prototype keys", () => {
    const vars = { name: "ok" };
    expect(expandVars("{{toString}} {{constructor}} {{hasOwnProperty}} {{name}}", vars)).toBe(
      "{{toString}} {{constructor}} {{hasOwnProperty}} ok",
    );
  });

  test("treats replacement special patterns literally", () => {
    const vars = { dollar: "$& $$ $1 $' $`" };
    expect(expandVars("val={{dollar}}", vars)).toBe("val=$& $$ $1 $' $`");
  });

  test("expands in a single pass without recursion", () => {
    const vars = { a: "{{b}}", b: "ok" };
    expect(expandVars("{{a}}", vars)).toBe("{{b}}");
  });

  test("expands multiline markdown, tables, code blocks, and links", () => {
    const md = [
      "# {{title}}",
      "",
      "| Key | Value |",
      "| --- | --- |",
      "| Endpoint | [open]({{url}}) |",
      "",
      "- Token: `{{token}}`",
      "",
      "```json",
      '{"token":"{{token}}"}',
      "```",
    ].join("\n");
    const vars = {
      title: "API Report",
      url: "https://example.com/docs",
      token: "abc123",
    };
    expect(expandVars(md, vars)).toBe(
      [
        "# API Report",
        "",
        "| Key | Value |",
        "| --- | --- |",
        "| Endpoint | [open](https://example.com/docs) |",
        "",
        "- Token: `abc123`",
        "",
        "```json",
        '{"token":"abc123"}',
        "```",
      ].join("\n"),
    );
  });

  test("handles nested braces and empty braces like backend regex", () => {
    expect(expandVars("{{{a}}} {{}} {{   }}", { a: "val" })).toBe("{val} {{}} {{   }}");
  });
});

describe("inspectVarRefs", () => {
  test("deduplicates and preserves first-seen order", () => {
    const text = "{{ b }} {{missing1}} {{a}} {{b}} {{missing2}} {{missing1}} {{}} {{   }}";
    const summary = inspectVarRefs(text, { a: "1", b: "" });
    expect(summary).toEqual({
      resolved: ["b", "a"],
      missing: ["missing1", "missing2"],
    });
  });

  test("treats prototype keys as missing", () => {
    expect(inspectVarRefs("{{toString}} {{constructor}} {{ok}}", { ok: "yes" })).toEqual({
      resolved: ["ok"],
      missing: ["toString", "constructor"],
    });
  });

  test("returns empty lists when no references exist", () => {
    expect(inspectVarRefs("plain markdown without vars", { a: "1" })).toEqual({
      resolved: [],
      missing: [],
    });
  });
});
