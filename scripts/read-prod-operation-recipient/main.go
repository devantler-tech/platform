// Command read-prod-operation-recipient reads the approved public recipient for operation output.
package main

import (
	"fmt"
	"os"

	"github.com/devantler-tech/platform/internal/recipient"
)

func main() {
	key, err := recipient.ReadProduction(".sops.yaml", recipient.ProductionResource)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if _, err := fmt.Fprintln(os.Stdout, key); err != nil {
		os.Exit(1)
	}
}
