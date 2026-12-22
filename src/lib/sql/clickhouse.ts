import type { Completion } from "@codemirror/autocomplete";
import { SQLDialect } from "@codemirror/lang-sql";

/**
 * ClickHouse for the editor. Type and most function names are case-sensitive
 * there (`UInt64`, `toStartOfHour`), so completion offers them as the server
 * spells them, while highlighting ignores case like in every other dialect.
 */
const KEYWORDS = `add after alias all alter and anti any array as asc asof attach between both by case cast check
clear cluster codec column comment constraint create cross cube current database databases date default delete desc
describe detach dictionary dictionaries distinct distributed drop else empty end engine ephemeral estimate except
exchange exists explain expression extract false fetch fill final first flush following for format freeze from full
function functions global grant group grouping having hierarchical id if ilike in index indexes inf inject inner insert
interpolate intersect interval into is join kill last layout leading left lifetime like limit live local logs
materialize materialized max min modify move mutation nan no not null nulls offset on only optimize or order outer
outfile over overlay parallel partition paste policy populate preceding prewhere primary processlist profile projection
qualify quota range recursive refresh reload remove rename replace reset revoke right role rollup row rows sample
select semi set sets settings show source start stop substring sync syntax system table tables temporary test then
ties timeout timestamp to top totals trailing trim true truncate ttl type unbounded undrop union update use user using
values view views volume watch when where window with`;

const TYPES = `AggregateFunction Array BFloat16 Bool Date Date32 DateTime DateTime64 Decimal Decimal32 Decimal64
Decimal128 Decimal256 Dynamic Enum Enum8 Enum16 FixedString Float32 Float64 IPv4 IPv6 Int8 Int16 Int32 Int64 Int128
Int256 JSON LowCardinality Map Nested Nullable Point Polygon Ring SimpleAggregateFunction String Time Time64 Tuple
UInt8 UInt16 UInt32 UInt64 UInt128 UInt256 UUID Variant`;

const FUNCTIONS = `MergeTree ReplacingMergeTree SummingMergeTree AggregatingMergeTree CollapsingMergeTree
VersionedCollapsingMergeTree ReplicatedMergeTree SharedMergeTree Memory Buffer Kafka S3 URL File
abs any anyHeavy anyLast argMax argMin arrayConcat arrayCount arrayDistinct arrayElement arrayExists arrayFilter
arrayFirst arrayFlatten arrayJoin arrayMap arrayReduce arraySort arrayStringConcat arraySum arrayUniq arrayZip avg
avgIf bitmapCardinality ceil cityHash64 coalesce concat corr count countIf countEqual currentDatabase dateDiff dateName
dateTrunc dictGet dictGetOrDefault dictHas domain empty endsWith exponentialMovingAverage extractAll finalizeAggregation
floor formatDateTime formatReadableQuantity formatReadableSize formatReadableTimeDelta fromUnixTimestamp
generateUUIDv4 generateUUIDv7 greatest groupArray groupArrayArray groupBitOr groupUniqArray has hasAll hasAny hex if
ifNull indexOf intDiv isNaN isNotNull isNull JSONExtract JSONExtractInt JSONExtractString JSONHas
lagInFrame leadInFrame least length lower match max maxIf median min minIf multiIf neighbor notEmpty now now64 nullIf
numbers parseDateTimeBestEffort parseDateTimeBestEffortOrNull position positionCaseInsensitive quantile quantiles
quantileTDigest rand range remote replaceAll replaceOne replaceRegexpAll replaceRegexpOne reverse round row_number
runningDifference simpleJSONExtractString sipHash64 splitByChar splitByString startsWith substring sum sumIf sumMap
timeSlot toDate toDateTime toDateTime64 toDayOfMonth toDayOfWeek toDecimal64 toFloat64 toHour toInt32 toInt64
toMinute toMonday toMonth toQuarter toStartOfDay toStartOfFifteenMinutes toStartOfFiveMinutes toStartOfHour
toStartOfInterval toStartOfMinute toStartOfMonth toStartOfQuarter toStartOfWeek toStartOfYear toString toTypeName
toUInt32 toUInt64 toUnixTimestamp toYYYYMM toYYYYMMDD toYear today topK transform trimBoth tuple tupleElement unhex uniq
uniqCombined uniqExact uniqHLL12 uniqIf upper version windowFunnel yesterday`;

const list = (words: string) => words.split(/\s+/);

/** Lowercase name to the spelling the server takes. */
const SPELLING = new Map([...list(FUNCTIONS), ...list(TYPES)].map((w) => [w.toLowerCase(), w]));

export const ClickHouse = SQLDialect.define({
	keywords: list(KEYWORDS).join(" "),
	types: TYPES.toLowerCase().replace(/\s+/g, " "),
	builtin: list(FUNCTIONS.toLowerCase())
		.filter((w) => !list(KEYWORDS).includes(w))
		.join(" "),
	backslashEscapes: true,
	slashComments: true,
	hashComments: true,
	doubleDollarQuotedStrings: true,
	operatorChars: "*+-%<>!=&|^/~?:",
	identifierQuotes: "`\"",
});

export function clickhouseCompletion(label: string, type: string): Completion {
	// Keywords that are also functions or types (any, array, date...) stay keywords.
	return { label: type === "keyword" ? label : (SPELLING.get(label) ?? label), type, boost: -1 };
}
