// Package workerengine defines the small command boundary shared by local OCI
// and cluster-native worker launchers. Worker protocol and lifecycle policy
// remain in localworker and agentworker.
package workerengine

import "context"

type Runner func(context.Context, []byte, int64, ...string) ([]byte, error)

type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e == nil || e.Err == nil {
		return "worker command failed"
	}
	return e.Err.Error()
}

func (e *ExitError) Unwrap() error { return e.Err }

func (e *ExitError) ExitCode() int {
	if e == nil {
		return -1
	}
	return e.Code
}
