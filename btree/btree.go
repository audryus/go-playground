package main

import (
	"fmt"
	"strings"
)

type Comparator[T any] func(a, b T) int

type Tree[T any] struct {
	root *Node[T]
	size int
	Cmp  Comparator[T]
}

func New[T any](cmp Comparator[T]) *Tree[T] {
	return &Tree[T]{Cmp: cmp}
}

type Node[T any] struct {
	Value T
	Left  *Node[T]
	Right *Node[T]
}

func (t *Tree[T]) Insert(v T) bool {
	var inserted bool

	t.root, inserted = t.insert(t.root, v)

	if inserted {
		t.size++
	}

	return inserted
}

func (t *Tree[T]) insert(n *Node[T], v T) (*Node[T], bool) {
	if n == nil {
		return &Node[T]{Value: v}, true
	}
	switch c := t.Cmp(v, n.Value); {
	case c < 0:
		n.Left, _ = t.insert(n.Left, v)
	case c > 0:
		n.Right, _ = t.insert(n.Right, v)
	default:
		return n, false
	}
	return n, true
}

func (t *Tree[T]) Search(v T) *Node[T] {
	current := t.root

	for current != nil {
		switch c := t.Cmp(v, current.Value); {
		case c < 0:
			current = current.Left

		case c > 0:
			current = current.Right

		default:
			return current
		}
	}

	return nil
}
func (t *Tree[T]) InOrder(fn func(T)) {
	var walk func(*Node[T])

	walk = func(n *Node[T]) {
		if n == nil {
			return
		}

		walk(n.Left)
		fn(n.Value)
		walk(n.Right)
	}

	walk(t.root)
}

type Person struct {
	Name string
	Age  int
}

func main() {
	tree := New(func(a, b Person) int {
		if a.Age != b.Age {
			return a.Age - b.Age
		}
		return strings.Compare(a.Name, b.Name)
	})

	people := []Person{
		{"Ana", 30},
		{"Bob", 25},
		{"Carlos", 40},
		{"Daniel", 20},
		{"Eva", 27},
		{"Felipe", 35},
		{"Gabriela", 50},
	}

	for _, p := range people {
		tree.Insert(p)
	}

	fmt.Println("\nIn-order:")
	tree.InOrder(func(p Person) {
		fmt.Printf("%s (%d)\n", p.Name, p.Age)
	})

	result := tree.Search(Person{Age: 27, Name: "Eva"})

	if result != nil {
		fmt.Println("\nFound:", result.Value)
	}
}
