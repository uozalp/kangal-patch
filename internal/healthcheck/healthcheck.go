// Package healthcheck compiles and evaluates the CEL expressions of PatchPlan health checks.
package healthcheck

import (
	"fmt"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
)

// Variables bound for every expression: the whole object and its common top-level fields.
var variables = []string{"object", "metadata", "spec", "status"}

var env = func() *cel.Env {
	opts := make([]cel.EnvOption, len(variables))
	for i, v := range variables {
		opts[i] = cel.Variable(v, cel.DynType)
	}
	e, err := cel.NewEnv(opts...)
	if err != nil {
		panic(err)
	}
	return e
}()

// Compile parses and type-checks expr and requires it to return a bool.
func Compile(expr string) (cel.Program, error) {
	ast, iss := env.Compile(expr)
	if iss.Err() != nil {
		return nil, iss.Err()
	}
	if ast.OutputType() != types.BoolType && ast.OutputType() != types.DynType {
		return nil, fmt.Errorf("expression must return bool, not %s", ast.OutputType())
	}
	return env.Program(ast)
}

// Eval runs prg against obj, an unstructured object. A non-bool result is an error.
func Eval(prg cel.Program, obj map[string]any) (bool, error) {
	vars := map[string]any{"object": obj}
	for _, v := range variables[1:] {
		field, ok := obj[v]
		if !ok {
			// Missing fields are empty maps so has(status.x) is false rather than an error.
			field = map[string]any{}
		}
		vars[v] = field
	}

	out, _, err := prg.Eval(vars)
	if err != nil {
		return false, err
	}
	passed, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("expression returned %T, not bool", out.Value())
	}
	return passed, nil
}
