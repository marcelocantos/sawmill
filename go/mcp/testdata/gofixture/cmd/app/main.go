// Copyright 2026 Example
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"

	"example.com/fixture/internal/backup"
	"example.com/fixture/internal/endpoint"
	"example.com/fixture/internal/store"
)

func main() {
	s, err := store.Open("db.sqlite")
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(backup.DefaultDir(s.DBPath()))
	fmt.Println(backup.StatusFile(s.DBPath()))
	dir, _ := endpoint.DefaultDir()
	fmt.Println(dir, backup.DefaultDir("x"))
	removed, err := backup.GCOldest(backup.DefaultDir(s.DBPath()), backup.Retention{Keep: 3})
	fmt.Println(removed, err)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		fmt.Println("no endpoint dir")
	}
	_ = os.Args
}
