import type { ForkComputeInstance } from "#/api/typesGenerated";

const gitInstanceId = "872f1712-5de4-43f5-ad52-e0f2e5b04b68";

/** Git inventory with one repository-scoped clone grant. */
export const MockComputeGit: ForkComputeInstance = {
	id: gitInstanceId,
	name: "engineering",
	type: "git/v1",
	profile: "regional",
	version: 3,
	operator: "infrastructure",
	limits: "10 GB storage",
	owner: "c947478a-c14f-4e87-afcd-7723637d8156",
	management: "external",
	lifetime: "until retirement",
	health: "degraded",
	observed_at: "2026-05-20T08:23:00Z",
	operations: ["clone", "push"],
	bindings: [
		{
			id: "137bbe47-c971-479a-b0d0-718dc9c51fd6",
			instance_id: gitInstanceId,
			consumer: "820e38cb-0e93-4e52-b2d8-b7bfe8fd0120",
			operation: "clone",
			scope: "orders",
			expires_at: "2027-05-01T00:00:00Z",
		},
	],
};

/** An app probe can report both usage in bytes and cost in microdollars. */
export const MockComputeApp: ForkComputeInstance = {
	...MockComputeGit,
	id: "ae6a7828-01f8-4034-b64d-4d7302c48c65",
	name: "orders-api",
	type: "server-app/v1",
	profile: "private-app",
	health: "healthy",
	usage: 537000000,
	cost: 4100000,
	operations: ["app.view", "app.publish", "app.rollback"],
	bindings: [],
};

/** Native projection with no adapter actions or metering. */
export const MockComputeWorkspace: ForkComputeInstance = {
	id: "8079debb-ccf1-4cfd-b7aa-93ceb4b661e8",
	name: "dev",
	type: "workspace/v1",
	profile: "linux",
	version: 1,
	operator: "Coder",
	limits: "",
	owner: "alex",
	management: "native",
	lifetime: "workspace",
	health: "unknown",
	operations: [],
	bindings: [],
};
