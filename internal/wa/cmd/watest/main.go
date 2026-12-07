// Command watest proves the real connection to WhatsApp: it asks for a pairing QR code in a
// temporary home and exits. It never prints the code and nobody scans it.
package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/delty/landline/internal/store"
	"github.com/delty/landline/internal/wa"
)

func main() {
	home, err := os.MkdirTemp(os.Getenv("WATEST_TMP"), "watest-")
	if err != nil {
		fmt.Println("temp home:", err)
		os.Exit(1)
	}
	defer os.RemoveAll(home)
	c, err := wa.New(home, func(*store.Event) (bool, error) { return true, nil },
		func(level, msg string, data any) { fmt.Printf("log %s: %s %v\n", level, msg, data) })
	if err != nil {
		fmt.Println("New:", err)
		os.RemoveAll(home)
		os.Exit(1)
	}
	fmt.Println("Paired():", c.Paired())
	state, detail := c.Health()
	fmt.Printf("Health(): %s (%s)\n", state, detail)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	var once sync.Once
	got := false
	err = c.Pair(ctx, func(code string, png []byte) {
		once.Do(func() {
			got = true
			fmt.Printf("QR received, %d chars (PNG %d bytes)\n", len(code), len(png))
			cancel() // the proof is done; do not wait for a scan
		})
	})
	fmt.Println("Pair returned:", err)
	if !got {
		os.RemoveAll(home)
		os.Exit(1)
	}
}
