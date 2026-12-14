package gesture_test

import (
	"fmt"
	"time"

	"github.com/open-ships/teleop/gesture"
)

func ExampleNewChecked() {
	cfg := gesture.DefaultConfig()
	cfg.HoldMinimum = -time.Second
	if _, err := gesture.NewChecked(cfg); err != nil {
		fmt.Println(err)
	}
	cfg.HoldMinimum = time.Second
	recognizer, err := gesture.NewChecked(cfg)
	fmt.Println(recognizer != nil, err)
	// Output:
	// gesture: HoldMinimum must be positive
	// true <nil>
}
