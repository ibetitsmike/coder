import type { ForkComputeInstance } from "#/api/forkCompute";

/** A stateful adapter unknown to the dashboard. */
export const MockComputeDatabase: ForkComputeInstance = {
	id: "872f1712-5de4-43f5-ad52-e0f2e5b04b68",
	name: "orders",
	type: "postgresql/v1",
	profile: "regional",
	version: 3,
	operator: "Infrastructure team",
	limits: "10 GB storage",
	owner: "Operations",
	management: "external",
	lifetime: "organization",
	health: "degraded",
	observed_at: "2026-05-20T08:23:00Z",
	usage: 537000000,
	cost: 4100000,
	operations: ["database.read", "database.write"],
	bindings: [
		{
			id: "137bbe47-c971-479a-b0d0-718dc9c51fd6",
			consumer: "workload/reports",
			operation: "database.read",
			scope: "public.orders",
			expires_at: "2027-05-01T00:00:00Z",
		},
	],
};

/** Native projection with no adapter actions or metering. */
export const MockComputeWorkspace: ForkComputeInstance = {
	id: "8079debb-ccf1-4cfd-b7aa-93ceb4b661e8",
	name: "alex/dev",
	type: "workspace/v1",
	profile: "",
	version: 0,
	operator: "Coder",
	limits: "",
	owner: "alex",
	management: "native",
	lifetime: "workspace",
	health: "unknown",
	operations: [],
	bindings: [],
};
