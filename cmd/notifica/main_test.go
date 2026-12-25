package main

import "testing"

func TestClientMaxRunning(t *testing.T) {
	// 0 na configuração desliga o teto; na fila, 0 seria "metade dos workers".
	for in, want := range map[int]int{0: -1, 1: 1, 5: 5} {
		if got := clientMaxRunning(in); got != want {
			t.Errorf("clientMaxRunning(%d) = %d, quer %d", in, got, want)
		}
	}
}
