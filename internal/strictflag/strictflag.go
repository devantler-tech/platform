// Package strictflag adds refusal checks to standard flag sets.
package strictflag

import (
	"flag"
	"fmt"
	"io"
)

// Parse parses args without printing flag errors and allows at most one
// assignment to each registered flag. Boolean flags retain their bare form.
func Parse(set *flag.FlagSet, args []string) error {
	set.SetOutput(io.Discard)
	set.VisitAll(func(f *flag.Flag) {
		if _, wrapped := f.Value.(*onceValue); !wrapped {
			f.Value = &onceValue{Value: f.Value, name: f.Name}
		}
	})
	return set.Parse(args)
}

type onceValue struct {
	flag.Value
	name string
	set  bool
}

func (v *onceValue) IsBoolFlag() bool {
	boolean, ok := v.Value.(interface{ IsBoolFlag() bool })
	return ok && boolean.IsBoolFlag()
}

func (v *onceValue) Set(value string) error {
	if v.set {
		return fmt.Errorf("--%s was given more than once", v.name)
	}
	v.set = true
	return v.Value.Set(value)
}
