package main

import (
	"strconv"
	"strings"
)

// mcpCaller is the identity the gateway already established: the consumer
// ext-auth stamped, parsed into a user id where it can be. There is no
// separate user-id header on the wire today, and `x-gpustack-access-key` names
// a key rather than a user, so the consumer is the identity contract.
//
// Authenticated is false for the anonymous consumer (`none`), which is what a
// public route produces for a caller with no credential.
type mcpCaller struct {
	UserID        int64
	Authenticated bool
}

// callerFromConsumer reads the consumer header's `gpustack-<user_id>` suffix.
// The server builds the consumer as `<access_key>.gpustack-<user_id>`, or as
// the bare suffix when the caller has no access key. A consumer without that
// suffix (the cluster token's `gpustack-server`, an unrecognised value) is
// authenticated but names no user, so an `allowed_principals` grant cannot
// match it.
func callerFromConsumer(consumer string) mcpCaller {
	if consumer == "" || consumer == anonymousConsumer {
		return mcpCaller{}
	}
	return mcpCaller{
		UserID:        userIDFromConsumer(consumer),
		Authenticated: true,
	}
}

func userIDFromConsumer(consumer string) int64 {
	tail := consumer
	if i := strings.LastIndex(consumer, "."); i >= 0 {
		tail = consumer[i+1:]
	}
	id, ok := strings.CutPrefix(tail, "gpustack-")
	if !ok {
		return 0
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// toolAllowed decides one tool for one caller. A tool the CR does not name is
// denied: the server is the only source of the tool table, and absence is how
// a not-yet-approved tool reaches the gateway (new tools default to disabled).
//
// Policy values mirror the route-level enum:
//
//	public               anyone, including an anonymous caller
//	authed (or absent)   any authenticated caller
//	allowed_principals   only a user in the tool's expanded grant list
//
// An unknown policy is denied rather than treated as public. The CR is
// server-rendered; a value this build cannot name must not widen access.
func (c PluginConfig) toolAllowed(name string, caller mcpCaller) bool {
	rule, ok := c.toolsByName[name]
	if !ok || !rule.Enabled {
		return false
	}
	switch rule.Policy {
	case "", accessPolicyAuthed:
		return caller.Authenticated
	case accessPolicyPublic:
		return true
	case accessPolicyAllowedPrincipals:
		_, granted := rule.Users[caller.UserID]
		return granted && caller.UserID > 0
	default:
		return false
	}
}
