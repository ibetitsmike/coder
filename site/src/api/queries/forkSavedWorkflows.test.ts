import { MutationObserver, QueryClient } from "react-query";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as forkSavedWorkflowsApi from "#/api/forkSavedWorkflows";
import type {
	ForkSavedWorkflow,
	ForkSavedWorkflowMetadata,
} from "#/api/typesGenerated";
import { mockApiError } from "#/testHelpers/entities";
import {
	MockForkOrganizationSavedWorkflowMetadata,
	MockForkSavedWorkflow,
	MockForkSavedWorkflowMetadata,
} from "#/testHelpers/forkSavedWorkflows";
import {
	createSavedWorkflow,
	deleteSavedWorkflow,
	isSameScope,
	organizationSavedWorkflowACLKey,
	SavedWorkflowChangedError,
	type SavedWorkflowScope,
	savedWorkflow,
	savedWorkflowKey,
	savedWorkflowsKey,
	shareSavedWorkflow,
	updateSavedWorkflow,
	updateSavedWorkflowACL,
} from "./forkSavedWorkflows";

const scope: SavedWorkflowScope = {
	tier: "user",
	organizationId: MockForkSavedWorkflowMetadata.organization_id,
};
const name = MockForkSavedWorkflowMetadata.name;

const MockForkSavedWorkflowCreated: ForkSavedWorkflow = {
	...MockForkSavedWorkflow,
	id: "saved-workflow-created",
	updated_at: "2030-01-01T00:00:00Z",
	script: 'def main(args):\n    log("Created.")\n',
};

const MockForkSavedWorkflowNewer: ForkSavedWorkflow = {
	...MockForkSavedWorkflowCreated,
	id: "saved-workflow-newer",
	updated_at: "2030-01-02T00:00:00Z",
};

const MockForkSavedWorkflowOlder: ForkSavedWorkflow = {
	...MockForkSavedWorkflowCreated,
	id: "saved-workflow-older",
	updated_at: "2029-01-01T00:00:00Z",
};

const MockForkSavedWorkflowDeleted: ForkSavedWorkflow = {
	...MockForkSavedWorkflowCreated,
	id: "saved-workflow-deleted",
	updated_at: "2028-01-01T00:00:00Z",
};

const MockForkSavedWorkflowRecreated: ForkSavedWorkflow = {
	...MockForkSavedWorkflowCreated,
	id: "saved-workflow-recreated",
	updated_at: "2030-01-01T00:00:00.000900Z",
};

const MockForkSavedWorkflowCreatedBeforeRecreate: ForkSavedWorkflow = {
	...MockForkSavedWorkflowCreated,
	updated_at: "2030-01-01T00:00:00.000450Z",
};

const MockForkSavedWorkflowShared: ForkSavedWorkflow = {
	...MockForkSavedWorkflowCreated,
	id: "saved-workflow-shared",
	user_id: undefined,
};

const metadataOf = ({
	script: _script,
	...metadata
}: ForkSavedWorkflow): ForkSavedWorkflowMetadata => metadata;

const MockForkSavedWorkflowOtherMetadata: ForkSavedWorkflowMetadata = {
	...metadataOf(MockForkSavedWorkflowCreated),
	id: "saved-workflow-other",
	name: "other-workflow",
};

const mockCreateRequest = {
	name,
	description: MockForkSavedWorkflowMetadata.description,
	script: 'def main(args):\n    log("hi")\n',
};

// Mutation results are written with no refetch in flight to replace them.
const createQueryClient = () => {
	const queryClient = new QueryClient({
		defaultOptions: { queries: { retry: false } },
	});
	vi.spyOn(queryClient, "invalidateQueries").mockResolvedValue();
	return queryClient;
};

afterEach(() => {
	vi.restoreAllMocks();
});

describe("createSavedWorkflow", () => {
	it("creates an organization workflow in the organization's list only", async () => {
		const queryClient = createQueryClient();
		const organizationScope: SavedWorkflowScope = {
			...scope,
			tier: "organization",
		};
		queryClient.setQueryData(savedWorkflowsKey(scope), []);
		queryClient.setQueryData(savedWorkflowsKey(organizationScope), []);
		const created = MockForkSavedWorkflowCreated;
		const createOrganization = vi
			.spyOn(forkSavedWorkflowsApi, "createOrganizationSavedWorkflow")
			.mockResolvedValue(created);
		const createUser = vi.spyOn(
			forkSavedWorkflowsApi,
			"createUserSavedWorkflow",
		);

		await new MutationObserver(
			queryClient,
			createSavedWorkflow(queryClient),
		).mutate({ scope: organizationScope, req: mockCreateRequest });

		expect(createOrganization).toHaveBeenCalledWith(
			scope.organizationId,
			mockCreateRequest,
		);
		expect(createUser).not.toHaveBeenCalled();
		expect(
			queryClient.getQueryData(savedWorkflowsKey(organizationScope)),
		).toEqual([metadataOf(created)]);
		expect(queryClient.getQueryData(savedWorkflowsKey(scope))).toEqual([]);
	});

	it("replaces an older same-name workflow in the detail cache", async () => {
		const queryClient = createQueryClient();
		const detailKey = savedWorkflowKey(scope, name);
		const older: ForkSavedWorkflow = {
			...MockForkSavedWorkflowCreated,
			id: "deleted-elsewhere",
			script: "def main(args):\n    pass",
			updated_at: "2020-01-01T00:00:00Z",
		};
		queryClient.setQueryData(savedWorkflowsKey(scope), []);
		queryClient.setQueryData(detailKey, older);
		vi.spyOn(
			forkSavedWorkflowsApi,
			"createUserSavedWorkflow",
		).mockResolvedValue(MockForkSavedWorkflowCreated);

		await new MutationObserver(
			queryClient,
			createSavedWorkflow(queryClient),
		).mutate({ scope, req: mockCreateRequest });

		expect(queryClient.getQueryData(detailKey)).toEqual(
			MockForkSavedWorkflowCreated,
		);
	});

	it.each([
		["a later change", MockForkSavedWorkflowNewer],
		["a later recreate", MockForkSavedWorkflowRecreated],
	])("keeps a listed row that shows %s", async (_case, listed) => {
		const queryClient = createQueryClient();
		const listKey = savedWorkflowsKey(scope);
		queryClient.setQueryData(listKey, [metadataOf(listed)]);
		vi.spyOn(
			forkSavedWorkflowsApi,
			"createUserSavedWorkflow",
		).mockResolvedValue(MockForkSavedWorkflowCreatedBeforeRecreate);

		await new MutationObserver(
			queryClient,
			createSavedWorkflow(queryClient),
		).mutate({ scope, req: mockCreateRequest });

		expect(queryClient.getQueryData(listKey)).toEqual([metadataOf(listed)]);
	});

	it("replaces an older listed row of a deleted workflow with the created one", async () => {
		const queryClient = createQueryClient();
		const listKey = savedWorkflowsKey(scope);
		queryClient.setQueryData(listKey, [
			metadataOf(MockForkSavedWorkflowDeleted),
		]);
		vi.spyOn(
			forkSavedWorkflowsApi,
			"createUserSavedWorkflow",
		).mockResolvedValue(MockForkSavedWorkflowCreated);

		await new MutationObserver(
			queryClient,
			createSavedWorkflow(queryClient),
		).mutate({ scope, req: mockCreateRequest });

		expect(queryClient.getQueryData(listKey)).toEqual([
			metadataOf(MockForkSavedWorkflowCreated),
		]);
	});
});

describe("updateSavedWorkflow", () => {
	it("sends expect_id when the caller names the revision it opened", async () => {
		const queryClient = createQueryClient();
		const update = vi
			.spyOn(forkSavedWorkflowsApi, "updateUserSavedWorkflow")
			.mockResolvedValue(MockForkSavedWorkflowCreated);

		await new MutationObserver(
			queryClient,
			updateSavedWorkflow(queryClient),
		).mutate({ scope, name, req: { description: "New." }, id: "wf-1" });

		expect(update).toHaveBeenCalledWith(
			scope.organizationId,
			name,
			{ description: "New." },
			{ expect_id: "wf-1" },
		);
	});

	it("writes unconditionally without an id", async () => {
		const queryClient = createQueryClient();
		const update = vi
			.spyOn(forkSavedWorkflowsApi, "updateUserSavedWorkflow")
			.mockResolvedValue(MockForkSavedWorkflowCreated);

		await new MutationObserver(
			queryClient,
			updateSavedWorkflow(queryClient),
		).mutate({ scope, name, req: { description: "New." } });

		expect(update).toHaveBeenCalledWith(
			scope.organizationId,
			name,
			{ description: "New." },
			undefined,
		);
	});

	it("updates the listed row and the fetched workflow", async () => {
		const queryClient = createQueryClient();
		const listKey = savedWorkflowsKey(scope);
		const detailKey = savedWorkflowKey(scope, name);
		queryClient.setQueryData(listKey, [metadataOf(MockForkSavedWorkflowOlder)]);
		queryClient.setQueryData(detailKey, MockForkSavedWorkflowOlder);
		const updated = MockForkSavedWorkflowCreated;
		vi.spyOn(
			forkSavedWorkflowsApi,
			"updateUserSavedWorkflow",
		).mockResolvedValue(updated);

		await new MutationObserver(
			queryClient,
			updateSavedWorkflow(queryClient),
		).mutate({ scope, name, req: { description: "New." } });

		expect(queryClient.getQueryData(listKey)).toEqual([metadataOf(updated)]);
		expect(queryClient.getQueryData(detailKey)).toEqual(updated);
	});

	it("keeps a cached change that is newer than the response", async () => {
		const queryClient = createQueryClient();
		const listKey = savedWorkflowsKey(scope);
		const newer = MockForkSavedWorkflowNewer;
		queryClient.setQueryData(listKey, [metadataOf(newer)]);
		vi.spyOn(
			forkSavedWorkflowsApi,
			"updateUserSavedWorkflow",
		).mockResolvedValue(MockForkSavedWorkflowCreated);

		await new MutationObserver(
			queryClient,
			updateSavedWorkflow(queryClient),
		).mutate({ scope, name, req: { description: "Old." } });

		expect(queryClient.getQueryData(listKey)).toEqual([metadataOf(newer)]);
	});

	it("settles a rejected update without waiting for the list refetch", async () => {
		const queryClient = createQueryClient();
		vi.mocked(queryClient.invalidateQueries).mockReturnValue(
			new Promise(() => {}),
		);
		vi.spyOn(
			forkSavedWorkflowsApi,
			"updateUserSavedWorkflow",
		).mockRejectedValue(mockApiError({ message: "Invalid." }));

		await expect(
			new MutationObserver(
				queryClient,
				updateSavedWorkflow(queryClient),
			).mutate({ scope, name, req: { description: "New." } }),
		).rejects.toBeDefined();
	});
});

describe("deleteSavedWorkflow", () => {
	it("sends expect_id and removes the workflow from the list", async () => {
		const queryClient = createQueryClient();
		const listKey = savedWorkflowsKey(scope);
		const detailKey = savedWorkflowKey(scope, name);
		queryClient.setQueryData(listKey, [
			metadataOf(MockForkSavedWorkflowCreated),
		]);
		queryClient.setQueryData(detailKey, MockForkSavedWorkflowCreated);
		const get = vi.spyOn(forkSavedWorkflowsApi, "getUserSavedWorkflow");
		const remove = vi
			.spyOn(forkSavedWorkflowsApi, "deleteUserSavedWorkflow")
			.mockResolvedValue();

		await new MutationObserver(
			queryClient,
			deleteSavedWorkflow(queryClient),
		).mutate({ scope, name, id: MockForkSavedWorkflowCreated.id });

		expect(remove).toHaveBeenCalledWith(scope.organizationId, name, {
			expect_id: MockForkSavedWorkflowCreated.id,
		});
		expect(get).not.toHaveBeenCalled();
		expect(queryClient.getQueryData(listKey)).toEqual([]);
		expect(queryClient.getQueryData(detailKey)).toBeUndefined();
	});

	it("deletes nothing when the name holds another workflow", async () => {
		const queryClient = createQueryClient();
		const listKey = savedWorkflowsKey(scope);
		const listed = [metadataOf(MockForkSavedWorkflowCreated)];
		queryClient.setQueryData(listKey, listed);
		const remove = vi
			.spyOn(forkSavedWorkflowsApi, "deleteUserSavedWorkflow")
			.mockRejectedValue(mockApiError({ message: "Conflict.", status: 409 }));

		await expect(
			new MutationObserver(
				queryClient,
				deleteSavedWorkflow(queryClient),
			).mutate({ scope, name, id: MockForkSavedWorkflowCreated.id }),
		).rejects.toBeInstanceOf(SavedWorkflowChangedError);

		expect(remove).toHaveBeenCalledWith(scope.organizationId, name, {
			expect_id: MockForkSavedWorkflowCreated.id,
		});
		expect(queryClient.getQueryData(listKey)).toEqual(listed);
		expect(queryClient.invalidateQueries).toHaveBeenCalledWith({
			queryKey: listKey,
		});
	});

	it("keeps a same-name workflow cached while the delete was in flight", async () => {
		const queryClient = createQueryClient();
		const listKey = savedWorkflowsKey(scope);
		const detailKey = savedWorkflowKey(scope, name);
		queryClient.setQueryData(listKey, [
			metadataOf(MockForkSavedWorkflowCreated),
		]);
		vi.spyOn(
			forkSavedWorkflowsApi,
			"deleteUserSavedWorkflow",
		).mockImplementation(async () => {
			queryClient.setQueryData(listKey, [
				metadataOf(MockForkSavedWorkflowRecreated),
			]);
			queryClient.setQueryData(detailKey, MockForkSavedWorkflowRecreated);
		});

		await new MutationObserver(
			queryClient,
			deleteSavedWorkflow(queryClient),
		).mutate({ scope, name, id: MockForkSavedWorkflowCreated.id });

		expect(queryClient.getQueryData(listKey)).toEqual([
			metadataOf(MockForkSavedWorkflowRecreated),
		]);
		expect(queryClient.getQueryData(detailKey)).toEqual(
			MockForkSavedWorkflowRecreated,
		);
	});

	it("reports a change when the workflow is gone by the time of the delete", async () => {
		const queryClient = createQueryClient();
		const listKey = savedWorkflowsKey(scope);
		const listed = [metadataOf(MockForkSavedWorkflowCreated)];
		queryClient.setQueryData(listKey, listed);
		vi.spyOn(
			forkSavedWorkflowsApi,
			"deleteUserSavedWorkflow",
		).mockRejectedValue(mockApiError({ message: "Not found.", status: 404 }));

		await expect(
			new MutationObserver(
				queryClient,
				deleteSavedWorkflow(queryClient),
			).mutate({ scope, name, id: MockForkSavedWorkflowCreated.id }),
		).rejects.toBeInstanceOf(SavedWorkflowChangedError);

		expect(queryClient.getQueryData(listKey)).toEqual(listed);
		expect(queryClient.invalidateQueries).toHaveBeenCalledWith({
			queryKey: listKey,
		});
	});
});

describe("shareSavedWorkflow", () => {
	const organizationScope: SavedWorkflowScope = {
		...scope,
		tier: "organization",
	};

	it("moves the workflow from the personal list to the organization list and refetches both", async () => {
		const queryClient = createQueryClient();
		const listKey = savedWorkflowsKey(scope);
		const detailKey = savedWorkflowKey(scope, name);
		const organizationListKey = savedWorkflowsKey(organizationScope);
		queryClient.setQueryData(listKey, [
			metadataOf(MockForkSavedWorkflowCreated),
		]);
		queryClient.setQueryData(detailKey, MockForkSavedWorkflowCreated);
		queryClient.setQueryData(organizationListKey, [
			MockForkOrganizationSavedWorkflowMetadata,
		]);
		const share = vi
			.spyOn(forkSavedWorkflowsApi, "shareUserSavedWorkflow")
			.mockResolvedValue(MockForkSavedWorkflowShared);

		await new MutationObserver(
			queryClient,
			shareSavedWorkflow(queryClient),
		).mutate({
			organizationId: scope.organizationId,
			name,
			id: MockForkSavedWorkflowCreated.id,
		});

		expect(share).toHaveBeenCalledWith(scope.organizationId, name, {
			expect_id: MockForkSavedWorkflowCreated.id,
		});
		expect(queryClient.getQueryData(listKey)).toEqual([]);
		expect(queryClient.getQueryData(detailKey)).toBeUndefined();
		// The response stays listed if the organization refetch fails.
		expect(queryClient.getQueryData(organizationListKey)).toEqual([
			metadataOf(MockForkSavedWorkflowShared),
			MockForkOrganizationSavedWorkflowMetadata,
		]);
		expect(
			queryClient.getQueryData(savedWorkflowKey(organizationScope, name)),
		).toEqual(MockForkSavedWorkflowShared);
		expect(queryClient.invalidateQueries).toHaveBeenCalledWith({
			queryKey: listKey,
		});
		expect(queryClient.invalidateQueries).toHaveBeenCalledWith({
			queryKey: savedWorkflowsKey(organizationScope),
		});
	});

	it("keeps the personal row when the server rejects the move", async () => {
		const queryClient = createQueryClient();
		const listKey = savedWorkflowsKey(scope);
		const detailKey = savedWorkflowKey(scope, name);
		const listed = [metadataOf(MockForkSavedWorkflowCreated)];
		queryClient.setQueryData(listKey, listed);
		queryClient.setQueryData(detailKey, MockForkSavedWorkflowCreated);
		vi.spyOn(forkSavedWorkflowsApi, "shareUserSavedWorkflow").mockRejectedValue(
			mockApiError({
				message: "The organization already has a workflow with this name.",
				status: 409,
			}),
		);

		await expect(
			new MutationObserver(queryClient, shareSavedWorkflow(queryClient)).mutate(
				{
					organizationId: scope.organizationId,
					name,
					id: MockForkSavedWorkflowCreated.id,
				},
			),
		).rejects.toBeTruthy();

		expect(queryClient.getQueryData(listKey)).toEqual(listed);
		expect(queryClient.getQueryData(detailKey)).toEqual(
			MockForkSavedWorkflowCreated,
		);
		expect(queryClient.invalidateQueries).toHaveBeenCalledWith({
			queryKey: savedWorkflowsKey(organizationScope),
		});
	});

	it("drops the personal row when the workflow to share is gone", async () => {
		const queryClient = createQueryClient();
		const listKey = savedWorkflowsKey(scope);
		queryClient.setQueryData(listKey, [
			metadataOf(MockForkSavedWorkflowCreated),
			MockForkSavedWorkflowOtherMetadata,
		]);
		vi.spyOn(forkSavedWorkflowsApi, "shareUserSavedWorkflow").mockRejectedValue(
			mockApiError({ message: "Resource not found", status: 404 }),
		);

		await expect(
			new MutationObserver(queryClient, shareSavedWorkflow(queryClient)).mutate(
				{
					organizationId: scope.organizationId,
					name,
					id: MockForkSavedWorkflowCreated.id,
				},
			),
		).rejects.toBeTruthy();

		expect(queryClient.getQueryData(listKey)).toEqual([
			MockForkSavedWorkflowOtherMetadata,
		]);
	});
});

describe("savedWorkflow", () => {
	it("drops a listed row that 404s unless a refetch replaced it", async () => {
		const queryClient = createQueryClient();
		const listKey = savedWorkflowsKey(scope);
		queryClient.setQueryData(listKey, [
			metadataOf(MockForkSavedWorkflowCreated),
		]);
		vi.spyOn(forkSavedWorkflowsApi, "getUserSavedWorkflow").mockRejectedValue(
			mockApiError({ message: "Not found.", status: 404 }),
		);

		await expect(
			queryClient.fetchQuery(savedWorkflow(queryClient, scope, name)),
		).rejects.toMatchObject({
			status: 404,
			response: { data: { message: "Not found." } },
		});
		expect(queryClient.getQueryData(listKey)).toEqual([]);
	});
});

describe("isSameScope", () => {
	it("treats the same tier and organization as the same scope", () => {
		expect(isSameScope(scope, { ...scope })).toBe(true);
		expect(isSameScope(scope, { ...scope, tier: "organization" })).toBe(false);
		expect(isSameScope(scope, { ...scope, organizationId: "other-org" })).toBe(
			false,
		);
	});
});

describe("updateSavedWorkflowACL", () => {
	it("invalidates the ACL, the list, and the workflow", async () => {
		const queryClient = createQueryClient();
		vi.spyOn(
			forkSavedWorkflowsApi,
			"updateOrganizationSavedWorkflowACL",
		).mockResolvedValue();
		const organizationScope: SavedWorkflowScope = {
			...scope,
			tier: "organization",
		};

		await new MutationObserver(
			queryClient,
			updateSavedWorkflowACL(queryClient),
		).mutate({
			organizationId: scope.organizationId,
			name,
			req: { user_roles: { [MockForkSavedWorkflowMetadata.id]: "read" } },
		});

		expect(queryClient.invalidateQueries).toHaveBeenCalledWith(
			expect.objectContaining({
				queryKey: organizationSavedWorkflowACLKey(scope.organizationId, name),
			}),
		);
		expect(queryClient.invalidateQueries).toHaveBeenCalledWith(
			expect.objectContaining({
				queryKey: savedWorkflowsKey(organizationScope),
			}),
		);
		expect(queryClient.invalidateQueries).toHaveBeenCalledWith(
			expect.objectContaining({
				queryKey: savedWorkflowKey(organizationScope, name),
			}),
		);
	});
});
