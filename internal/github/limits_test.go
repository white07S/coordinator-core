package github

import (
	"fmt"
	"testing"
)

func TestETagCacheEvictsLeastRecentlyUsed(t *testing.T) {
	for _, access := range []string{"etag", "body", "put"} {
		t.Run(access, func(t *testing.T) {
			c := newETagCache()
			for i := range etagCacheSize {
				c.put(fmt.Sprint(i), "tag", []byte("body"), "link")
			}
			switch access {
			case "etag":
				c.etag("0")
			case "body":
				c.body("0")
			case "put":
				c.put("0", "updated", []byte("body"), "link")
			}
			c.put("new", "tag", nil, "")
			if _, ok := c.body("0"); !ok {
				t.Fatal("recently used entry evicted")
			}
			if _, ok := c.body("1"); ok {
				t.Fatal("least recently used entry retained")
			}
			if len(c.entries) != etagCacheSize {
				t.Fatal("unbounded cache")
			}
		})
	}
}
