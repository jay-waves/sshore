package main

import "testing"

func TestNavigation(t *testing.T) {
	for _, tc := range []struct {
		kill uint32
		want string
	}{
		{1, "BCD"}, {2, "AD"}, {3, "ABD"}, {4, "ABC"},
	} {
		w := workspace{shells: make(map[uint32]*shell)}
		v := new(frontend)
		for i := uint32(1); i <= 4; i++ {
			s := &shell{id: i, screen: i%2 == 0}
			new(domain).push(s)
			w.link(v.current, s)
			w.shells[i] = s
			v.current = s
		}
		d := w.shells[4]
		if !w.shells[3].persistent() || w.previous(d) != w.shells[3] {
			t.Fatal("wrong domain")
		}
		for _, s := range w.shells[tc.kill].cut().stack {
			delete(w.shells, s.id)
		}
		var got string
		for i, ch := range "ABCD" {
			if w.shells[uint32(i+1)] != nil {
				got += string(ch)
			}
		}
		if got != tc.want {
			t.Fatalf("kill %d: got %s want %s", tc.kill, got, tc.want)
		}
		if (tc.kill == 2 || tc.kill == 3) && w.previous(d) != nil {
			t.Fatal("spliced a broken return path")
		}
	}
}

func TestSplit(t *testing.T) {
	a, b, c := &shell{id: 1, screen: true}, &shell{id: 2}, &shell{id: 3}
	d := new(domain)
	d.push(a)
	d.push(b)
	d.push(c)
	tail := b.cut()
	if d.top() != a || tail.top() != c || tail.persistent() || b.domain != c.domain || tail.back != 0 {
		t.Fatal("invalid split")
	}
}
