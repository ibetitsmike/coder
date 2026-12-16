// This file is fork code: the fork-secret-warnings scanner. It runs the
// portable ruleset in forkSecretRules.json over chat text in the browser and
// reports where a value that looks like a credential is. A match carries the
// rule and its offsets only, never the matched value, so callers cannot copy a
// value into warning text, logs or telemetry by accident.

import ruleset from "./forkSecretRules.json";

type ForkSecretRule = {
	id: string;
	label: string;
	pattern: string;
	caseInsensitive?: boolean;
	matchGroup?: number;
	valueGroup?: number;
	minEntropy?: number;
	minClasses?: number;
	excludeValue?: string;
};

type ForkSecretMatch = {
	ruleId: string;
	label: string;
	/** Offset of the first matched character in the scanned text. */
	start: number;
	/** Offset after the last matched character in the scanned text. */
	end: number;
};

type CompiledRule = ForkSecretRule & {
	regex: RegExp;
	exclude?: RegExp;
};

const compiledRules: readonly CompiledRule[] = ruleset.rules.map(
	(rule: ForkSecretRule) => ({
		...rule,
		regex: new RegExp(
			rule.pattern,
			`g${rule.caseInsensitive ? "i" : ""}${rule.matchGroup === undefined ? "" : "d"}`,
		),
		exclude: rule.excludeValue ? new RegExp(rule.excludeValue) : undefined,
	}),
);

/** Shannon entropy of value in bits per character. */
export const forkSecretEntropy = (value: string): number => {
	if (!value) {
		return 0;
	}
	const counts = new Map<string, number>();
	for (const char of value) {
		counts.set(char, (counts.get(char) ?? 0) + 1);
	}
	let entropy = 0;
	for (const count of counts.values()) {
		const p = count / value.length;
		entropy -= p * Math.log2(p);
	}
	return entropy;
};

/** How many of lower case, upper case, digit and other value contains. */
export const forkSecretCharClasses = (value: string): number =>
	[/[a-z]/, /[A-Z]/, /[0-9]/, /[^a-zA-Z0-9]/].filter((re) => re.test(value))
		.length;

const isSecretValue = (rule: CompiledRule, value: string): boolean =>
	(rule.minEntropy === undefined ||
		forkSecretEntropy(value) >= rule.minEntropy) &&
	(rule.minClasses === undefined ||
		forkSecretCharClasses(value) >= rule.minClasses) &&
	!rule.exclude?.test(value);

/**
 * The places in text that look like credentials, ordered by start offset.
 * Matches of different rules can overlap.
 */
export const scanForkSecrets = (text: string): ForkSecretMatch[] => {
	const matches: ForkSecretMatch[] = [];
	if (!text) {
		return matches;
	}
	for (const rule of compiledRules) {
		rule.regex.lastIndex = 0;
		for (
			let match = rule.regex.exec(text);
			match !== null;
			match = rule.regex.exec(text)
		) {
			if (match[0] === "") {
				rule.regex.lastIndex++;
				continue;
			}
			const [start, end] =
				rule.matchGroup === undefined
					? [match.index, match.index + match[0].length]
					: (match.indices?.[rule.matchGroup] ?? []);
			if (start === undefined || end === undefined) {
				continue;
			}
			const value =
				rule.valueGroup === undefined
					? text.slice(start, end)
					: match[rule.valueGroup];
			if (value !== undefined && isSecretValue(rule, value)) {
				matches.push({ ruleId: rule.id, label: rule.label, start, end });
			}
		}
	}
	return matches.sort((a, b) => a.start - b.start || a.end - b.end);
};

type ForkSecretSpan = { start: number; end: number };

/**
 * The non-empty overlaps of matches with spans, such as the text nodes of an
 * editor. Both lists must be ordered by start offset, and spans must not
 * overlap each other, so one ordered pass finds every overlap without testing
 * each match against each span.
 */
export const forkSecretOverlaps = <S extends ForkSecretSpan>(
	matches: readonly ForkSecretSpan[],
	spans: readonly S[],
): { span: S; start: number; end: number }[] => {
	const overlaps: { span: S; start: number; end: number }[] = [];
	let first = 0;
	for (const match of matches) {
		while (first < spans.length && spans[first].end <= match.start) {
			first++;
		}
		for (let i = first; i < spans.length && spans[i].start < match.end; i++) {
			const span = spans[i];
			const start = Math.max(match.start, span.start);
			const end = Math.min(match.end, span.end);
			if (start < end) {
				overlaps.push({ span, start, end });
			}
		}
	}
	return overlaps;
};

/** Whether text holds anything that looks like a credential. */
export const hasForkSecret = (text: string): boolean =>
	scanForkSecrets(text).length > 0;

/** The distinct labels of matches, in order of first appearance. */
export const forkSecretLabels = (
	matches: readonly ForkSecretMatch[],
): string[] => [...new Set(matches.map((match) => match.label))];
