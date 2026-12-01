package forum

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/airencracken/comfylib/navigation"
)

var readingBoard = regexp.MustCompile(`^/boards/[1-9][0-9]{0,18}$`)
var readingRow = regexp.MustCompile(`^(topic|recent-post|bookmark)-[1-9][0-9]{0,18}$`)

func readingList(u *url.URL) string {
	if u == nil {
		return ""
	}
	var prefix string
	switch u.Path {
	case "/recent":
		prefix = "recent-post-"
	case "/bookmarks":
		prefix = "bookmark-"
	case "/archive", "/search":
		prefix = "topic-"
	default:
		if !readingBoard.MatchString(u.Path) {
			return ""
		}
		prefix = "topic-"
	}
	if u.Fragment != "" && !(strings.HasPrefix(u.Fragment, prefix) && readingRow.MatchString(u.Fragment)) {
		return ""
	}
	return u.String()
}

func readingLink(detail, origin, row string) string {
	return navigation.Link(detail, navigation.Anchor(origin, row))
}

func bookmarkReturn(bookmarks []readingBookmark, i int, list string) string {
	switch {
	case i+1 < len(bookmarks):
		i++
	case i > 0:
		i--
	default:
		return navigation.Anchor(list, "bookmarks")
	}
	return navigation.Anchor(list, fmt.Sprintf("bookmark-%d", bookmarks[i].TopicID))
}

func bookmarkListReturn(raw string) string {
	u := navigation.Local(raw)
	if u == nil || u.Path != "/bookmarks" {
		return "/bookmarks"
	}
	if u.Fragment == "bookmarks" {
		return u.String()
	}
	if list := readingList(u); list != "" {
		return list
	}
	return "/bookmarks"
}
