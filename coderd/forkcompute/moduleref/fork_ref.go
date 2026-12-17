// Package moduleref defines the exact Terraform module references supported
// by both the registry and the provisioner pool. Callers authorize hosts.
package moduleref

import (
	"regexp"
	"strings"
)

var (
	host     = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
	part     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
	provider = regexp.MustCompile(`^[a-z0-9]{1,64}$`)
	version  = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)
)

// ValidHost checks a registry or download hostname without a port.
func ValidHost(name string) bool {
	return len(name) <= 253 && host.MatchString(name)
}

// ValidNamespace checks a single module namespace.
func ValidNamespace(name string) bool {
	return part.MatchString(name)
}

// Valid checks a hostless namespace/name/provider and a pinned x.y.z version.
func Valid(address, pin string) bool {
	ns, rest, _ := strings.Cut(address, "/")
	name, system, _ := strings.Cut(rest, "/")
	return ValidNamespace(ns) && part.MatchString(name) && provider.MatchString(system) && version.MatchString(pin)
}
