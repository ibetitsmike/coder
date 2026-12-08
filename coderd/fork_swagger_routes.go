package coderd

// ForkRoutesWithoutDescription lists fork routes, formatted as
// "<method> <route>", that the API reference publishes without a
// @Description. Upstream's coderdtest.VerifySwaggerDefinitions now requires
// every published route to carry one; these fork routes predate that
// requirement. Prefer adding a @Description to the route and removing it
// from this list over growing it.
var ForkRoutesWithoutDescription = []string{
	"get /api/v2/chats/fork/organizations/{organization}/subagent-limits",
	"get /api/v2/chats/fork/organizations/{organization}/token-budget",
	"get /api/v2/chats/fork/organizations/{organization}/wakeup-caps",
	"put /api/v2/chats/fork/organizations/{organization}/subagent-limits",
	"put /api/v2/chats/fork/organizations/{organization}/token-budget",
	"put /api/v2/chats/fork/organizations/{organization}/wakeup-caps",
}
