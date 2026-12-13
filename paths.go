package main

import "os"

// defaultKalshiHome returns the durable state root: ~/.kalshi.
func defaultKalshiHome() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "/home/user/.kalshi"
	}
	return home + "/.kalshi"
}

// kalshiDataDir ensures ~/.kalshi/data exists and returns its path.
func kalshiDataDir() string {
	dir := defaultKalshiHome() + "/data"
	_ = os.MkdirAll(dir, 0755)
	return dir
}

// kalshiLogDir ensures ~/.kalshi/logs exists and returns its path.
func kalshiLogDir() string {
	dir := defaultKalshiHome() + "/logs"
	_ = os.MkdirAll(dir, 0755)
	return dir
}
