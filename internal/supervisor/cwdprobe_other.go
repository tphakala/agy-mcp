//go:build !linux && !windows && !darwin

package supervisor

// cwdProbeSuffix stub so the package builds on platforms without a supervision
// implementation. Run refuses early there (proc.Supported is false), so startError
// is never reached.
const cwdProbeSuffix = ""
