export type TokenKind = "kw" | "str" | "num" | "cmt" | "key" | "fn" | "op";

export interface HighlightToken {
  text: string;
  kind?: TokenKind;
}

const GO_KEYWORDS = new Set([
  "break", "case", "chan", "const", "continue", "default", "defer", "else",
  "fallthrough", "for", "func", "go", "goto", "if", "import", "interface",
  "map", "package", "range", "return", "select", "struct", "switch", "type",
  "var", "true", "false", "nil", "iota", "error", "string", "int", "int64",
  "bool", "byte", "any",
]);

const JS_KEYWORDS = new Set([
  "async", "await", "break", "case", "catch", "class", "const", "continue",
  "default", "delete", "do", "else", "export", "extends", "false", "finally",
  "for", "from", "function", "if", "import", "in", "instanceof", "interface",
  "let", "new", "null", "of", "return", "switch", "this", "throw", "true",
  "try", "type", "typeof", "undefined", "var", "void", "while", "yield",
]);

const SQL_KEYWORDS = new Set([
  "SELECT", "FROM", "WHERE", "INSERT", "INTO", "VALUES", "UPDATE", "SET",
  "DELETE", "CREATE", "TABLE", "INDEX", "IF", "NOT", "EXISTS", "ALTER", "ADD",
  "COLUMN", "PRIMARY", "KEY", "ORDER", "BY", "ASC", "DESC", "LIMIT", "OFFSET",
  "AND", "OR", "NULL", "DEFAULT", "AS", "JOIN", "LEFT", "INNER", "ON", "GROUP",
  "COUNT", "COALESCE", "CASE", "WHEN", "THEN", "ELSE", "END", "DROP",
]);

const SHELL_KEYWORDS = new Set([
  "if", "then", "else", "elif", "fi", "for", "in", "do", "done", "while",
  "case", "esac", "function", "export", "local", "return", "exit", "echo",
  "cd", "ls", "cat", "grep", "curl", "go", "git", "pnpm", "make", "docker",
]);

function normalizeLang(lang: string): string {
  const l = lang.toLowerCase().trim();
  if (l === "golang") return "go";
  if (l === "typescript" || l === "tsx" || l === "jsx" || l === "javascript") return "js";
  if (l === "ts") return "js";
  if (l === "sh" || l === "shell" || l === "zsh") return "bash";
  if (l === "yml") return "yaml";
  return l;
}

export function highlightCode(code: string, rawLang: string): HighlightToken[] {
  const lang = normalizeLang(rawLang);
  if (!code) return [];

  if (lang === "diff") {
    const out: HighlightToken[] = [];
    const lines = code.split("\n");
    for (let i = 0; i < lines.length; i++) {
      const line = lines[i] + (i < lines.length - 1 ? "\n" : "");
      if (line.startsWith("+") && !line.startsWith("+++")) {
        out.push({ text: line, kind: "str" });
      } else if (line.startsWith("-") && !line.startsWith("---")) {
        out.push({ text: line, kind: "op" });
      } else if (line.startsWith("@@")) {
        out.push({ text: line, kind: "kw" });
      } else if (line.startsWith("diff ") || line.startsWith("index ")) {
        out.push({ text: line, kind: "cmt" });
      } else {
        out.push({ text: line });
      }
    }
    return out;
  }

  const tokens: HighlightToken[] = [];
  let i = 0;
  const n = code.length;

  const pushPlain = (txt: string) => {
    if (!txt) return;
    const last = tokens[tokens.length - 1];
    if (last && !last.kind) {
      last.text += txt;
    } else {
      tokens.push({ text: txt });
    }
  };

  while (i < n) {
    const ch = code[i];

    // Comments: // or /* */ or # or --
    if ((lang === "go" || lang === "js" || lang === "css" || lang === "json") && ch === "/" && code[i + 1] === "/") {
      const end = code.indexOf("\n", i);
      const slice = end === -1 ? code.slice(i) : code.slice(i, end);
      tokens.push({ text: slice, kind: "cmt" });
      i += slice.length;
      continue;
    }
    if ((lang === "go" || lang === "js" || lang === "css") && ch === "/" && code[i + 1] === "*") {
      const end = code.indexOf("*/", i + 2);
      const slice = end === -1 ? code.slice(i) : code.slice(i, end + 2);
      tokens.push({ text: slice, kind: "cmt" });
      i += slice.length;
      continue;
    }
    if ((lang === "bash" || lang === "yaml") && ch === "#" && (i === 0 || code[i - 1] === " " || code[i - 1] === "\n" || code[i - 1] === "\t")) {
      const end = code.indexOf("\n", i);
      const slice = end === -1 ? code.slice(i) : code.slice(i, end);
      tokens.push({ text: slice, kind: "cmt" });
      i += slice.length;
      continue;
    }
    if (lang === "sql" && ch === "-" && code[i + 1] === "-") {
      const end = code.indexOf("\n", i);
      const slice = end === -1 ? code.slice(i) : code.slice(i, end);
      tokens.push({ text: slice, kind: "cmt" });
      i += slice.length;
      continue;
    }

    // HTML/XML tags
    if ((lang === "html" || lang === "xml") && ch === "<") {
      if (code.startsWith("<!--", i)) {
        const end = code.indexOf("-->", i + 4);
        const slice = end === -1 ? code.slice(i) : code.slice(i, end + 3);
        tokens.push({ text: slice, kind: "cmt" });
        i += slice.length;
        continue;
      }
      const close = code.indexOf(">", i + 1);
      if (close !== -1 && close - i < 120) {
        tokens.push({ text: code.slice(i, close + 1), kind: "kw" });
        i = close + 1;
        continue;
      }
    }

    // Strings: ", ', `
    if (ch === '"' || ch === "'" || ch === "`") {
      const quote = ch;
      let j = i + 1;
      while (j < n) {
        if (code[j] === "\\" && quote !== "`") {
          j += 2;
          continue;
        }
        if (code[j] === quote) {
          j++;
          break;
        }
        if (code[j] === "\n" && quote !== "`") {
          break;
        }
        j++;
      }
      const raw = code.slice(i, j);
      if (lang === "json" && quote === '"') {
        let k = j;
        while (k < n && (code[k] === " " || code[k] === "\t")) k++;
        if (code[k] === ":") {
          tokens.push({ text: raw, kind: "key" });
          i = j;
          continue;
        }
      }
      tokens.push({ text: raw, kind: "str" });
      i = j;
      continue;
    }

    // Numbers
    if (ch >= "0" && ch <= "9" && (i === 0 || !/[A-Za-z0-9_]/.test(code[i - 1]))) {
      let j = i + 1;
      while (j < n && /[0-9a-fA-FxX._]/.test(code[j])) j++;
      tokens.push({ text: code.slice(i, j), kind: "num" });
      i = j;
      continue;
    }

    // YAML keys at start of line
    if (lang === "yaml" && (i === 0 || code[i - 1] === "\n" || code[i - 1] === " ") && /[A-Za-z0-9_.-]/.test(ch)) {
      let j = i;
      while (j < n && /[A-Za-z0-9_.-]/.test(code[j])) j++;
      if (code[j] === ":") {
        tokens.push({ text: code.slice(i, j), kind: "key" });
        i = j;
        continue;
      }
    }

    // Identifiers / Keywords
    if (/[A-Za-z_]/.test(ch)) {
      let j = i + 1;
      while (j < n && /[A-Za-z0-9_-]/.test(code[j])) j++;
      const word = code.slice(i, j);
      if (lang === "go" && GO_KEYWORDS.has(word)) {
        tokens.push({ text: word, kind: "kw" });
      } else if (lang === "js" && JS_KEYWORDS.has(word)) {
        tokens.push({ text: word, kind: "kw" });
      } else if (lang === "sql" && SQL_KEYWORDS.has(word.toUpperCase())) {
        tokens.push({ text: word, kind: "kw" });
      } else if (lang === "bash" && SHELL_KEYWORDS.has(word)) {
        tokens.push({ text: word, kind: "kw" });
      } else if (lang === "json" && (word === "true" || word === "false" || word === "null")) {
        tokens.push({ text: word, kind: "kw" });
      } else if (lang === "css" && code[j] === ":") {
        tokens.push({ text: word, kind: "key" });
      } else if ((lang === "go" || lang === "js") && code[j] === "(") {
        tokens.push({ text: word, kind: "fn" });
      } else {
        pushPlain(word);
      }
      i = j;
      continue;
    }

    pushPlain(ch);
    i++;
  }

  return tokens;
}
