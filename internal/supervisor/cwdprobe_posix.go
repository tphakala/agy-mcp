//go:build linux || darwin

package supervisor

// cwdProbeSuffix is what startError appends to a working directory to check it.
// Looking up "." inside the directory needs search permission on it, as the chdir
// does. A made-up name would not do: a failed automount can answer not-found, which
// would read as a usable directory and blame agy (issue #299).
const cwdProbeSuffix = "/."
