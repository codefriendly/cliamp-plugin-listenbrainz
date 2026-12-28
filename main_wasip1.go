package main

import (
	cliamp "codefriendly.example/cliamp-plugin-listenbrainz/sdk"
)

func main() {}

func init() {
	cliamp.Handle = newPlugin(cliamp.Call).handle
}
