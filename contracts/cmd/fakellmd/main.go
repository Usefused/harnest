// Command fakellmd runs the contract fake model standalone for manual debugging.
package main

import (
	"fmt"
	"os"
	"os/signal"

	"harnest.dev/harnest/contracts/fakellm"
)

// main starts a fake model that answers every request with one fixed text.
func main() {
	text := "hello from the fake model"
	// An optional argument overrides the canned answer.
	if len(os.Args) > 1 {
		text = os.Args[1]
	}
	server := fakellm.Start(fakellm.Text(text))
	defer server.Close()
	fmt.Println(server.URL())
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	<-stop
}
