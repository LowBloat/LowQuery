import type { ColumnInfo, ValueKind } from "./api";

/** TSV for pasting into spreadsheets. NULL becomes an empty cell. */
export function cellsToTsv(rows: (string | null)[][]): string {
	return rows
		.map((r) =>
			r
				.map((v) => {
					if (v === null) return "";
					return /[\t\n\r"]/.test(v) ? `"${v.replace(/"/g, '""')}"` : v;
				})
				.join("\t"),
		)
		.join("\n");
}

/**
 * RFC 4180 CSV with a configurable separator. Values starting with `=`, `+`,
 * `-` or `@` get an apostrophe prefix so spreadsheets do not treat them as
 * formulas, except numbers.
 */
export function toCsv(columns: ColumnInfo[], rows: (string | null)[][], sep = ","): string {
	const esc = (v: string | null, kind: ValueKind) => {
		if (v === null) return "";
		let s = v;
		if (kind !== "number" && /^[=+\-@\t\r]/.test(s)) s = `'${s}`;
		return s.includes(sep) || /["\n\r]/.test(s) ? `"${s.replace(/"/g, '""')}"` : s;
	};
	const head = columns.map((c) => esc(c.name, "text")).join(sep);
	const body = rows.map((r) => r.map((v, i) => esc(v, columns[i]?.kind ?? "text")).join(sep));
	return [head, ...body].join("\r\n");
}

export function toJson(columns: ColumnInfo[], rows: (string | null)[][]): string {
	const objs = rows.map((r) => Object.fromEntries(columns.map((c, i) => [c.name, r[i]])));
	return JSON.stringify(objs, null, 2);
}

/** Value for the viewer: indented JSON when possible. */
export function formatValue(v: string, kind: ValueKind): string {
	if (kind === "json" || /^\s*[[{]/.test(v)) {
		try {
			return JSON.stringify(JSON.parse(v), null, 2);
		} catch {
			// MongoDB documents use shell literals (ObjectId("..."), ISODate("...")).
			return /^\s*[[{]/.test(v) ? indentLiteral(v) : v;
		}
	}
	return v;
}

/**
 * Indents a JavaScript object or array literal like JSON.stringify(_, null, 2),
 * keeping strings and calls such as ObjectId("...") as they are.
 */
export function indentLiteral(v: string): string {
	let out = "";
	let depth = 0;
	let parens = 0;
	const nl = () => "\n" + "  ".repeat(depth);
	for (let i = 0; i < v.length; i++) {
		const c = v[i];
		if (c === '"' || c === "'") {
			let j = i + 1;
			while (j < v.length && v[j] !== c) j += v[j] === "\\" ? 2 : 1;
			out += v.slice(i, j + 1);
			i = j;
		} else if (c === "(" || c === ")") {
			parens += c === "(" ? 1 : -1;
			out += c;
		} else if (parens > 0) {
			out += c;
		} else if (c === "{" || c === "[") {
			const close = c === "{" ? "}" : "]";
			let j = i + 1;
			while (v[j] === " ") j++;
			if (v[j] === close) {
				out += c + close;
				i = j;
			} else {
				depth++;
				out += c + nl();
			}
		} else if (c === "}" || c === "]") {
			depth = Math.max(0, depth - 1);
			out += nl() + c;
		} else if (c === ",") {
			out += "," + nl();
			while (v[i + 1] === " ") i++;
		} else {
			out += c;
		}
	}
	return out;
}

export function download(filename: string, content: string, type: string) {
	const blob = new Blob([content], { type });
	const url = URL.createObjectURL(blob);
	const a = document.createElement("a");
	a.href = url;
	a.download = filename;
	document.body.append(a);
	a.click();
	a.remove();
	setTimeout(() => URL.revokeObjectURL(url), 1000);
}
