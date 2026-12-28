package hooks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"
)

// hookRun is one start of a hook: the program with its arguments, the folder and
// the whole environment it starts with, and what it reads from stdin.
type hookRun struct {
	argv  []string
	dir   string
	env   []string
	stdin string
}

// hookRunner runs a hook to its end and returns what it printed and its exit
// code. runInProcess answers on every machine without a process. The integration
// tests ask the same tables of the real programs, which holds runInProcess to
// what the machine's own sh and bash do with the same lines.
type hookRunner func(t *testing.T, run hookRun) (output string, exitCode int)

// standInHead opens every stand-in for gc in these tests.
const standInHead = "#!/bin/sh\n"

// runInProcess runs the line of a shell (SHELL -c LINE) with a Bash interpreter
// inside this test binary, whichever shell is named. A program the line calls is
// looked up as a shell does and must be a stand-in, which the same interpreter
// runs: no process is started, so no real gc can be either.
func runInProcess(t *testing.T, run hookRun) (output string, exitCode int) {
	t.Helper()
	if len(run.argv) != 3 || run.argv[1] != "-c" {
		t.Fatalf("runInProcess runs the line of a shell, not %q", run.argv)
	}
	var out bytes.Buffer
	script := shellScript{name: run.argv[0], text: run.argv[2]}
	err := script.run(t.Context(), run.dir, run.env, strings.NewReader(run.stdin), &out, &out)
	var exit interp.ExitStatus
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("running %q: %v", run.argv, err)
	}
	return out.String(), int(exit)
}

// shellScript is a text for a shell: name is its $0 and args are its $1 and on.
type shellScript struct {
	name, text string
	args       []string
}

func (script shellScript) run(ctx context.Context, dir string, env []string, stdin io.Reader, stdout, stderr io.Writer) error {
	file, err := syntax.NewParser().Parse(strings.NewReader(script.text), script.name)
	if err != nil {
		return fmt.Errorf("parsing the script: %w", err)
	}
	shell, err := interp.New(
		interp.Dir(dir),
		interp.Env(expand.ListEnviron(env...)),
		interp.Params(append([]string{"--"}, script.args...)...),
		interp.StdIO(stdin, stdout, stderr),
		interp.ExecHandlers(func(interp.ExecHandlerFunc) interp.ExecHandlerFunc { return runStandIn }),
	)
	if err != nil {
		return fmt.Errorf("making the shell: %w", err)
	}
	return shell.Run(ctx, file)
}

// runStandIn takes the place of starting a program.
func runStandIn(ctx context.Context, args []string) error {
	caller := interp.HandlerCtx(ctx)
	program, err := interp.LookPathDir(caller.Dir, caller.Env, args[0])
	if err != nil {
		if _, err := fmt.Fprintf(caller.Stderr, "%s: not found\n", args[0]); err != nil {
			return err
		}
		return interp.ExitStatus(127)
	}
	text, err := os.ReadFile(program)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(string(text), standInHead) {
		return fmt.Errorf("%s is no stand-in of this test and is not started", program)
	}
	exported := map[string]string{}
	for name, variable := range caller.Env.Each {
		if variable.IsSet() && variable.Exported {
			exported[name] = variable.String()
		} else {
			delete(exported, name)
		}
	}
	env := make([]string, 0, len(exported))
	for name, value := range exported {
		env = append(env, name+"="+value)
	}
	script := shellScript{name: program, text: string(text), args: args[1:]}
	return script.run(ctx, caller.Dir, env, caller.Stdin, caller.Stdout, caller.Stderr)
}
