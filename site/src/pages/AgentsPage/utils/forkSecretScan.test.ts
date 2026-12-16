import { describe, expect, it } from "vitest";
import fixtures from "./forkSecretFixtures.json";
import rules from "./forkSecretRules.json";
import {
	forkSecretCharClasses,
	forkSecretEntropy,
	forkSecretLabels,
	forkSecretOverlaps,
	hasForkSecret,
	scanForkSecrets,
} from "./forkSecretScan";

const ruleIds = (text: string) => [
	...new Set(scanForkSecrets(text).map((match) => match.ruleId)),
];

// mulberry32, so the generated sample is the same on every run.
const seededRandom = (seed: number) => {
	let state = seed >>> 0;
	return () => {
		state = (state + 0x6d2b79f5) >>> 0;
		let t = state;
		t = Math.imul(t ^ (t >>> 15), t | 1);
		t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
		return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
	};
};

const alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789";
const hex = "0123456789abcdef";
const base64 = `${alnum}+/`;
const base64url = `${alnum}-_`;
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ";

const words =
	"the build fails when we run tests on the branch after merging main please check logs and fix the flaky retry in the workspace agent config update docs review this pull request deploy staging".split(
		" ",
	);

// Values that chats carry every day and that are not credentials: IDs,
// hashes, digests, encoded blobs and prose that names secrets without
// holding one.
const benignSample = (count: number): string[] => {
	const random = seededRandom(605);
	const pick = <T>(items: readonly T[]) =>
		items[Math.floor(random() * items.length)];
	const chars = (alphabet: string, length: number) =>
		Array.from({ length }, () => pick([...alphabet])).join("");
	const sentence = (length: number) =>
		Array.from({ length }, () => pick(words)).join(" ");
	const uuid = () =>
		`${chars(hex, 8)}-${chars(hex, 4)}-4${chars(hex, 3)}-a${chars(hex, 3)}-${chars(hex, 12)}`;
	const generators: Array<() => string> = [
		() => `Request ${uuid()} failed, can you look?`,
		() => `commit ${chars(hex, 40)}`,
		() => `Fixed in ${chars(hex, 7)} and ${chars(hex, 12)}.`,
		() => `sha256: ${chars(hex, 64)}`,
		() => `"integrity": "sha512-${chars(base64, 86)}=="`,
		() => `image: ghcr.io/coder/coder@sha256:${chars(hex, 64)}`,
		() => `go.sum: github.com/a/b v1.2.3 h1:${chars(base64, 43)}=`,
		() => `payload ${chars(base64, 24 + Math.floor(random() * 160))}==`,
		() => `blob ${chars(base64url, 20 + Math.floor(random() * 80))}`,
		() => `ULID ${chars(crockford, 26)}`,
		() =>
			`pod coderd-${chars(hex, 10)}-${chars("bcdfghjklmnpqrstvwxz2456789", 5)} restarted`,
		() => `workspace ${uuid()} on agent ${uuid()}`,
		() => `chat_id=${uuid()}&page_token_count=${Math.floor(random() * 1e6)}`,
		() =>
			`v${Math.floor(random() * 3)}.${Math.floor(random() * 30)}.${Math.floor(random() * 10)}`,
		() =>
			`color #${chars(hex, 6)} and ip 10.${Math.floor(random() * 255)}.0.${Math.floor(random() * 255)}`,
		() => `${sentence(12)}.`,
		() => `export GITHUB_TOKEN=$${pick(["GH_TOKEN", "TOKEN", "CI_TOKEN"])}`,
		() =>
			`password: ${pick(["process.env.DB_PASSWORD", "settings.db.password", "${{ secrets.DB }}", "<redacted>", "********"])}`,
		() => `max_tokens: ${Math.floor(random() * 200000)}`,
		() =>
			`api_key=${pick(["YOUR_API_KEY", "REPLACE_ME", "$API_KEY", "os.environ"])}`,
	];
	return Array.from({ length: count }, (_, i) =>
		generators[i % generators.length](),
	);
};

// Hand-written messages in the shape of ordinary agent chats.
const realisticMessages = [
	"Can you review https://github.com/coder/coder/pull/12345 and check the migration?",
	"The test TestWorkspaceAgent/Reconnect failed in run 9876543210 with exit code 1.",
	"git log --oneline shows 3f9c2a1 feat: add retries, 8b7c6d5 fix: flake",
	"panic: runtime error: invalid memory address\ngoroutine 42 [running]:\nmain.main()\n\t/src/main.go:17 +0x1d",
	"kubectl get pods\nNAME                       READY   STATUS\ncoderd-7d9f8b6c5-x2k4q     1/1     Running\npostgres-0                 1/1     Running",
	'terraform plan: aws_instance.dev will be created\n  + ami = "ami-0abcdef1234567890"\n  + id  = (known after apply)',
	'In package-lock.json: "resolved": "https://registry.npmjs.org/react/-/react-19.1.0.tgz", "integrity": "sha512-FS+XFBNvn3GTAWq26joslQgWNoFu08F4kl0J4CgdNKADkdSGXQyTCnKteIAJy96Br6YbpEU1LSzV5dYtjMkMDg=="',
	"Set OPENAI_API_KEY in the deployment secrets, not in the repo.",
	"Rotate the token every 90 days and store the password in the vault.",
	"Use `coder tokens create --lifetime 24h` and paste nothing here.",
	"The JWT header is base64url encoded JSON; decode it with jq.",
	"Our AWS account id is 123456789012 and region us-east-1.",
	"docker pull ghcr.io/coder/coder:v2.20.0\nDigest: sha256:9b2a1c3d4e5f60718293a4b5c6d7e8f9012a3b4c5d6e7f8091a2b3c4d5e6f708",
	"Email from user@example.com about ticket #4521, priority P2.",
	"SELECT id, name FROM users WHERE id = 'b6f5c0de-2f3a-4c1d-9e8f-0a1b2c3d4e5f';",
	"The `secret` keyword in Rust is not reserved, but `crate` is.",
	'if token == "" { return errors.New("missing token") }',
	"const password = await promptForPassword();",
	'curl -H "Authorization: Bearer $CODER_SESSION_TOKEN" https://dev.coder.com/api/v2/users/me',
	"Here is the hash of the tarball: 5d41402abc4b2a76b9719d911017c592",
	"The ssh key fingerprint is SHA256:nThbg6kXUpJWGl7E1IGOCspRomTxdCARLviKw6E5SY8",
];

describe("forkSecretRules", () => {
	it("gives every rule an ID, a label and fixtures that hit it", () => {
		const ids = rules.rules.map((rule) => rule.id);
		expect(new Set(ids).size).toBe(ids.length);
		for (const rule of rules.rules) {
			expect(rule.label).not.toBe("");
		}
		const covered = new Set(fixtures.secrets.flatMap((f) => f.rules));
		expect([...covered].sort()).toEqual([...ids].sort());
	});
});

describe("scanForkSecrets", () => {
	it.each(fixtures.secrets)("finds the $name", ({ parts, rules }) => {
		expect(ruleIds(parts.join(""))).toEqual(rules);
	});

	it.each(fixtures.benign)("finds nothing in %j", (text) => {
		expect(scanForkSecrets(text)).toEqual([]);
	});

	it("reports offsets and labels but never the matched value", () => {
		const fixture = fixtures.secrets.find((f) => f.rules[0] === "github-token");
		const text = `before ${fixture?.parts.join("")} after`;
		const [match] = scanForkSecrets(text);
		expect(Object.keys(match).sort()).toEqual(
			["end", "label", "ruleId", "start"].sort(),
		);
		const token = fixture?.parts.join("").slice("git clone https://".length);
		expect(token).toMatch(/^ghp_/);
		expect(text.slice(match.start, match.end)).toBe(
			token?.replace("@github.com/example/repo.git", ""),
		);
		expect(JSON.stringify(match)).not.toContain(fixture?.parts[2]);
		expect(forkSecretLabels([match, match])).toEqual(["GitHub token"]);
	});

	it("highlights a private key from its header to its footer", () => {
		const fixture = fixtures.secrets.find(
			(f) => f.name === "OpenSSH private key",
		);
		const text = fixture?.parts.join("") ?? "";
		const [match] = scanForkSecrets(text);
		const found = text.slice(match.start, match.end);
		expect(found.startsWith("-----BEGIN OPENSSH")).toBe(true);
		expect(found.endsWith("PRIVATE KEY-----")).toBe(true);
	});

	it("measures entropy and character classes", () => {
		expect(forkSecretEntropy("")).toBe(0);
		expect(forkSecretEntropy("aaaa")).toBe(0);
		expect(forkSecretEntropy("abcd")).toBe(2);
		expect(forkSecretCharClasses("abc")).toBe(1);
		expect(forkSecretCharClasses("aB3!")).toBe(4);
	});

	it("finds nothing in realistic chat messages", () => {
		const flagged = realisticMessages.filter(hasForkSecret);
		expect(flagged).toEqual([]);
	});

	// docs/fork/secret-warnings.md reports this measurement. Update both
	// together.
	it("flags no message of a generated 10,000-message benign sample", () => {
		const sample = benignSample(10_000);
		const flagged = sample.filter(hasForkSecret);
		expect(flagged).toEqual([]);
	});

	it("scans a large paste quickly", () => {
		const text = `-----BEGIN PRIVATE KEY-----\n${"a".repeat(200_000)}`;
		const started = performance.now();
		scanForkSecrets(`${text}\n${"password= ".repeat(20_000)}`);
		expect(performance.now() - started).toBeLessThan(2_000);
	});

	// A JSON Web Token pattern that may start at any word boundary rescans the
	// rest of a long base64url run from each "eyJ" in it.
	it("scans a long run of JSON Web Token prefixes in linear time", () => {
		const started = performance.now();
		expect(scanForkSecrets("eyJ-".repeat(60_000))).toEqual([]);
		expect(performance.now() - started).toBeLessThan(1_000);
	});

	it("highlights a JSON Web Token without the character before it", () => {
		const fixture = fixtures.secrets.find((f) => f.rules[0] === "jwt");
		const token =
			fixture?.parts.join("").match(/eyJ[A-Za-z0-9_.-]+/)?.[0] ?? "";
		expect(token).not.toBe("");
		for (const text of [token, ` ${token}`, `"${token}"`, `a.${token}`]) {
			const [match] = scanForkSecrets(text);
			expect(match?.ruleId).toBe("jwt");
			expect(match.start).toBe(text.indexOf("eyJ"));
			expect(text.slice(match.start, match.end)).toBe(token);
		}
		expect(scanForkSecrets(`x-${token}`)).toEqual([]);
	});

	// Built at runtime so no complete token shape sits in the repository.
	it("skips hex API tokens that are placeholders or have the wrong length", () => {
		const shopify = ["shp", "at_"].join("");
		const digitalOcean = ["dop", "_v1_"].join("");
		for (const text of [
			`${shopify}${"0".repeat(32)}`,
			`${shopify}${"ab12".repeat(7)}`,
			`${digitalOcean}${"f".repeat(64)}`,
			`${digitalOcean}${"ab12".repeat(17)}`,
		]) {
			expect(scanForkSecrets(text)).toEqual([]);
		}
	});
});

describe("forkSecretOverlaps", () => {
	const spans = [
		{ id: "a", start: 0, end: 5 },
		{ id: "empty", start: 5, end: 5 },
		{ id: "break", start: 5, end: 6 },
		{ id: "b", start: 6, end: 12 },
		{ id: "c", start: 14, end: 20 },
	];
	const summary = (
		overlaps: { span: { id: string }; start: number; end: number }[],
	) => overlaps.map(({ span, start, end }) => [span.id, start, end]);

	it("clips each match to every span it touches", () => {
		const matches = [
			{ start: 3, end: 8 },
			{ start: 4, end: 7 },
			{ start: 10, end: 16 },
			{ start: 12, end: 14 },
			{ start: 25, end: 30 },
		];
		expect(summary(forkSecretOverlaps(matches, spans))).toEqual([
			["a", 3, 5],
			["break", 5, 6],
			["b", 6, 8],
			["a", 4, 5],
			["break", 5, 6],
			["b", 6, 7],
			["b", 10, 12],
			["c", 14, 16],
		]);
		expect(forkSecretOverlaps([], spans)).toEqual([]);
		expect(forkSecretOverlaps(matches, [])).toEqual([]);
	});

	it("keeps overlapping matches of different rules", () => {
		const fixture = fixtures.secrets.find((f) => f.name === "npm token");
		const text = fixture?.parts.join("") ?? "";
		const matches = scanForkSecrets(text);
		expect(matches.length).toBeGreaterThan(1);
		const overlaps = forkSecretOverlaps(matches, [
			{ start: 0, end: text.length },
		]);
		expect(overlaps.map(({ start, end }) => ({ start, end }))).toEqual(
			matches.map(({ start, end }) => ({ start, end })),
		);
	});

	// A large multi-line paste becomes one text node per line with a line
	// break between them. Testing every match against every node made a
	// 20,000-line log take seconds, so count the span reads instead of
	// timing them.
	it("reads each span a bounded number of times on a large paste", () => {
		const fixture = fixtures.secrets.find(
			(f) => f.name === "AWS access key ID",
		);
		const line = `log ${fixture?.parts.join("")}`;
		const lines = 20_000;
		const text = Array.from({ length: lines }, () => line).join("\n");
		const layout: { start: number; end: number }[] = [];
		for (let i = 0; i < lines; i++) {
			const start = i * (line.length + 1);
			layout.push({ start, end: start + line.length });
			if (i < lines - 1) {
				layout.push({
					start: start + line.length,
					end: start + line.length + 1,
				});
			}
		}
		const matches = scanForkSecrets(text);
		expect(matches.length).toBe(lines);
		// Fail fast instead of making hundreds of millions of reads.
		const budget = 10 * (layout.length + matches.length);
		let reads = 0;
		const counted = new Proxy(layout, {
			get(target, property, receiver) {
				if (typeof property === "string" && /^\d+$/.test(property)) {
					reads++;
					if (reads > budget) {
						throw new Error(`more than ${budget} span reads`);
					}
				}
				return Reflect.get(target, property, receiver);
			},
		});
		const overlaps = forkSecretOverlaps(matches, counted);
		expect(overlaps.length).toBe(lines);
		expect(reads).toBeLessThanOrEqual(budget);
	});
});
