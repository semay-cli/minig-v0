// Command minig is the minig local agent. All of it lives in the library
// package github.com/semay-cli/minig-v0, so another module can build the
// same binary with minig.Main.
package main

import "github.com/semay-cli/minig-v0"

func main() { minig.Main() }
