import { StreamLanguage, LanguageSupport } from "@codemirror/language";
import { completeFromList, type Completion, type CompletionContext, type CompletionResult } from "@codemirror/autocomplete";

/** Collection methods offered after `db.<collection>.`. */
const COLLECTION_METHODS = `find findOne aggregate countDocuments estimatedDocumentCount distinct insertOne insertMany
updateOne updateMany replaceOne deleteOne deleteMany findOneAndUpdate findOneAndReplace findOneAndDelete createIndex
createIndexes dropIndex dropIndexes getIndexes drop renameCollection stats validate explain`.split(/\s+/);

/** Cursor methods offered after `find(...)`. */
const CURSOR_METHODS = "sort limit skip projection hint collation maxTimeMS batchSize comment allowDiskUse count explain toArray".split(" ");

/** Methods of `db` itself. */
const DB_METHODS = `getCollection getSiblingDB runCommand adminCommand aggregate getCollectionNames getCollectionInfos
createCollection createView dropDatabase stats serverStatus version getName hostInfo currentOp killOp getUsers getRoles
createUser dropUser hello`.split(/\s+/);

/** Shell constructors and literals. */
const CONSTRUCTORS = "ObjectId ISODate Date NumberInt NumberLong NumberDecimal Decimal128 UUID BinData Timestamp MinKey MaxKey RegExp".split(" ");

/** Query and update operators, offered after `$`. */
const OPERATORS = `$eq $ne $gt $gte $lt $lte $in $nin $and $or $nor $not $exists $type $regex $options $expr $elemMatch $size $all
$text $search $set $unset $inc $mul $min $max $rename $push $pull $addToSet $pop $currentDate $setOnInsert $each $position
$match $group $project $sort $limit $skip $unwind $lookup $addFields $count $facet $bucket $sortByCount $replaceRoot $out
$merge $sum $avg $first $last $toUpper $toLower $concat $cond $ifNull $dateToString $objectToArray $arrayElemAt $filter
$map $reduce $sample $unionWith $setWindowFields`.split(/\s+/);

const KEYWORDS = new Set(["db", "show", "use", "new", "true", "false", "null", "undefined", "NaN", "Infinity"]);
const CONSTRUCTOR_SET = new Set(CONSTRUCTORS);

interface State {
	/** The last significant token could end an expression (so `/` divides). */
	afterValue: boolean;
	inComment: boolean;
}

const mongo = StreamLanguage.define<State>({
	name: "mongodb",
	startState: () => ({ afterValue: false, inComment: false }),
	token(stream, state) {
		if (state.inComment) {
			if (stream.skipTo("*/")) {
				stream.match("*/");
				state.inComment = false;
			} else stream.skipToEnd();
			return "comment";
		}
		if (stream.eatSpace()) return null;
		if (stream.match("//")) {
			stream.skipToEnd();
			return "comment";
		}
		if (stream.match("/*")) {
			state.inComment = true;
			return "comment";
		}
		const ch = stream.peek() ?? "";
		if (ch === '"' || ch === "'" || ch === "`") {
			stream.next();
			let escaped = false;
			while (!stream.eol()) {
				const c = stream.next();
				if (escaped) escaped = false;
				else if (c === "\\") escaped = true;
				else if (c === ch) break;
			}
			state.afterValue = true;
			// A quoted key ("name": ...) reads better as a property.
			return stream.match(/^\s*:/, false) ? "propertyName" : "string";
		}
		if (ch === "/" && !state.afterValue) {
			stream.next();
			let inClass = false;
			while (!stream.eol()) {
				const c = stream.next();
				if (c === "\\") stream.next();
				else if (c === "[") inClass = true;
				else if (c === "]") inClass = false;
				else if (c === "/" && !inClass) break;
			}
			stream.eatWhile(/[a-z]/);
			state.afterValue = true;
			return "regexp";
		}
		if (stream.match(/^-?(0x[0-9a-fA-F]+|\d[\d_]*(\.\d+)?([eE][+-]?\d+)?n?|\.\d+)/)) {
			state.afterValue = true;
			return "number";
		}
		if (stream.match(/^[A-Za-z_$][A-Za-z0-9_$]*/)) {
			const word = stream.current();
			state.afterValue = true;
			if (word.startsWith("$")) return "keyword";
			if (KEYWORDS.has(word)) return word === "db" ? "variableName.special" : "keyword";
			if (CONSTRUCTOR_SET.has(word)) return "typeName";
			if (stream.match(/^\s*:/, false)) return "propertyName";
			if (stream.match(/^\s*\(/, false)) return "variableName.function";
			return "variableName";
		}
		stream.next();
		state.afterValue = ch === ")" || ch === "]" || ch === "}";
		return "punctuation";
	},
	languageData: { commentTokens: { line: "//", block: { open: "/*", close: "*/" } }, closeBrackets: { brackets: ["(", "[", "{", "'", '"', "`"] } },
});

/**
 * MongoDB editor support: highlighting plus completion of collections
 * (after `db.`), their methods, cursor methods, operators and constructors.
 */
export function mongoSupport(collections: string[]): LanguageSupport {
	const words: Completion[] = [
		...["db", "show dbs", "show collections", "use "].map((label) => ({ label, type: "keyword" })),
		...CONSTRUCTORS.map((c) => ({ label: c, type: "class", apply: `${c}()` })),
	];
	const general = completeFromList(words);
	const source = (ctx: CompletionContext): CompletionResult | null | Promise<CompletionResult | null> => {
		const op = ctx.matchBefore(/\$[A-Za-z]*/);
		if (op) return { from: op.from, options: OPERATORS.map((o) => ({ label: o, type: "keyword" })) };
		const member = ctx.matchBefore(/[A-Za-z0-9_$.()"'\]\[]*\.[A-Za-z0-9_$]*/);
		if (member) {
			const dot = member.text.lastIndexOf(".");
			const before = member.text.slice(0, dot);
			const from = member.from + dot + 1;
			if (before === "db" || before.endsWith("getSiblingDB(")) {
				return {
					from,
					options: [
						...collections.map((c) => ({ label: c, type: "variable", detail: "collection" })),
						...DB_METHODS.map((m) => ({ label: m, type: "method" })),
					],
				};
			}
			if (/^db(\.[A-Za-z_$][\w$]*|\.getCollection\([^)]*\)|\.getSiblingDB\([^)]*\)\.[A-Za-z_$][\w$]*)$/.test(before)) {
				return { from, options: COLLECTION_METHODS.map((m) => ({ label: m, type: "method" })) };
			}
			if (before.endsWith(")")) return { from, options: CURSOR_METHODS.map((m) => ({ label: m, type: "method" })) };
			return null;
		}
		return general(ctx);
	};
	return new LanguageSupport(mongo, mongo.data.of({ autocomplete: source }));
}
