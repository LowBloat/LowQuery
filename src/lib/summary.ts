import type { ConnectionProfile } from "./api";

/** One-line description of a connection: `user@host`, the alias or the file. */
export function connectionSummary(p: ConnectionProfile): string {
	if (p.engine === "sqlite") return p.database.split(/[\\/]/).pop() ?? p.database;
	if (p.engine === "mongodb" && p.connectString.trim()) {
		// The hosts of the connection string, without its credentials.
		const rest = p.connectString.trim().replace(/^mongodb(\+srv)?:\/\//i, "");
		const hosts = rest.slice(rest.lastIndexOf("@") + 1).split(/[/?]/)[0];
		return p.user ? `${p.user}@${hosts}` : hosts;
	}
	const target =
		p.engine === "oracle" && p.oracleConnectType === "tns"
			? p.tnsAlias
			: p.engine === "oracle" && p.oracleConnectType === "custom"
				? "descriptor"
				: p.instance
					? `${p.host}\\${p.instance}`
					: p.host;
	if (p.engine === "sqlserver" && p.windowsAuth) return `Windows · ${target}`;
	return p.user ? `${p.user}@${target}` : target;
}
