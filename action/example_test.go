package action_test

import (
	"fmt"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/action"
)

func ExampleNewChecked() {
	button := teleop.ButtonFaceSouth
	_, err := action.NewChecked(action.OnButton("", button, teleop.PhasePressed))
	fmt.Println(err)
	mapper, err := action.NewChecked(action.OnButton("confirm", button, teleop.PhasePressed))
	fmt.Println(mapper != nil, err)
	// Output:
	// binding 0: action: binding has an empty action
	// true <nil>
}
