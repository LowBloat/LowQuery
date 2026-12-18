/**
 * mongosh commands the sidebar menus write for MongoDB. Collections are
 * named the short way (`db.orders`) in the database a new tab starts in, and
 * through `db.getSiblingDB("shop").getCollection("orders")` elsewhere.
 */

/** A JavaScript string literal (JSON quoting, which mongosh reads too). */
export const jsString = (s: string) => JSON.stringify(s);

/** Names `db.<name>` would read as a method of the database. */
const DB_METHODS = new Set([
	"runCommand", "adminCommand", "aggregate", "getCollection", "getCollectionNames", "getCollectionInfos",
	"createCollection", "createView", "dropDatabase", "stats", "serverStatus", "version", "getName",
	"getSiblingDB", "getMongo", "hostInfo", "currentOp", "killOp", "getUsers", "getRoles", "createUser",
	"dropUser", "hello", "isMaster", "serverBuildInfo", "ping",
]);

/** A field name as an object key: bare when it can be, quoted otherwise. */
export function fieldKey(name: string): string {
	return /^[A-Za-z_$][A-Za-z0-9_$]*$/.test(name) ? name : jsString(name);
}

/** How a command names a collection; `home` is the database the session is in. */
export function collectionRef(database: string, name: string, home: string): string {
	const coll = /^[A-Za-z_$][A-Za-z0-9_$]*$/.test(name) && !DB_METHODS.has(name) ? `.${name}` : `.getCollection(${jsString(name)})`;
	return database === home ? `db${coll}` : `db.getSiblingDB(${jsString(database)})${coll}`;
}

/** The database object: `db`, or `db.getSiblingDB("shop")`. */
export function databaseRef(database: string, home: string): string {
	return database === home ? "db" : `db.getSiblingDB(${jsString(database)})`;
}

/** A placeholder value for a field of this type, as the driver names types (int, string|null...). */
function sample(type: string): string {
	const t = type.split("|")[0];
	switch (t) {
		case "int":
		case "long":
		case "double":
		case "decimal":
			return "0";
		case "bool":
			return "true";
		case "date":
			return "new Date()";
		case "objectId":
			return "ObjectId()";
		case "array":
			return "[]";
		case "object":
			return "{}";
		default:
			return '""';
	}
}

export interface Field {
	name: string;
	typeName: string;
}

export const findCommand = (ref: string, fields: Field[] = []) =>
	fields.length
		? `${ref}.find(\n  {},\n  { ${fields.map((f) => `${fieldKey(f.name)}: 1`).join(", ")} }\n).limit(200)`
		: `${ref}.find({}).limit(200)`;

export const countCommand = (ref: string) => `${ref}.countDocuments({})`;

export function insertCommand(ref: string, fields: Field[]): string {
	const body = fields.filter((f) => f.name !== "_id").map((f) => `  ${fieldKey(f.name)}: ${sample(f.typeName)}`);
	return `${ref}.insertOne({\n${body.join(",\n")}\n})`;
}

export function updateCommand(ref: string, fields: Field[]): string {
	const set = fields.filter((f) => f.name !== "_id").slice(0, 3).map((f) => `${fieldKey(f.name)}: ${sample(f.typeName)}`);
	return `${ref}.updateOne(\n  { _id: ObjectId("...") },\n  { $set: { ${set.join(", ")} } }\n)`;
}

export const deleteCommand = (ref: string) => `${ref}.deleteOne({ _id: ObjectId("...") })`;

export const createIndexCommand = (ref: string, field: string) => `${ref}.createIndex({ ${fieldKey(field)}: 1 })`;

export const renameCommand = (ref: string, newName: string) => `${ref}.renameCollection(${jsString(newName)})`;

export const emptyCommand = (ref: string) => `${ref}.deleteMany({})`;

export const dropCommand = (ref: string) => `${ref}.drop()`;

/** A copy of a collection: its documents through $out, or an empty collection. */
export function duplicateCommand(database: string, ref: string, newName: string, withData: boolean, home: string): string {
	return withData
		? `${ref}.aggregate([{ $match: {} }, { $out: ${jsString(newName)} }])`
		: `${databaseRef(database, home)}.createCollection(${jsString(newName)})`;
}

export const createCollectionCommand = (database: string, name: string, home: string) =>
	`${databaseRef(database, home)}.createCollection(${jsString(name)})`;

export const viewTemplate = (database: string, home: string) =>
	`${databaseRef(database, home)}.createView("new_view", "source_collection", [\n  { $match: {} },\n  { $project: { _id: 1 } }\n])`;
