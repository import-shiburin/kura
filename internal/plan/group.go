package plan

import (
	"path/filepath"
	"sort"
	"strings"

	"kura/internal/scan"
)

// Item is what the packer places on one volume: a subtree, or a run of its
// children (DESIGN §4.1).
type Item struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"` // stored bytes, framing included
	Count int    `json:"files"`
	Dir   bool   `json:"dir"`

	Files      []*scan.File `json:"-"`
	Loose      []*scan.File `json:"-"` // objects of their own; the rest are in Containers
	Containers []Container  `json:"-"`
}

type node struct {
	name     string
	children map[string]*node
	files    []*scan.File
	size     int64
}

func newNode(name string) *node {
	return &node{name: name, children: make(map[string]*node)}
}

func (n *node) insert(parts []string, f *scan.File) {
	n.size += f.Size
	if len(parts) == 0 {
		n.files = append(n.files, f)
		return
	}
	c, ok := n.children[parts[0]]
	if !ok {
		c = newNode(parts[0])
		n.children[parts[0]] = c
	}
	c.insert(parts[1:], f)
}

// Group applies DESIGN §4.1. maxGroup counts source bytes, as it decides what a
// restore mounts together; Item.Size is stored bytes, as packing is capacity.
func Group(files []*scan.File, maxGroup int64, lay Layout) []Item {
	if len(files) == 0 {
		return nil
	}
	root := newNode("")
	for _, f := range files {
		dir := filepath.Dir(f.Path)
		parts := strings.Split(strings.Trim(dir, "/"), "/")
		if len(parts) == 1 && parts[0] == "" {
			parts = nil
		}
		root.insert(parts, f)
	}

	var items []Item
	emit(root, "", maxGroup, lay, &items)
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return items
}

func emit(n *node, path string, maxGroup int64, lay Layout, out *[]Item) {
	if n.size <= maxGroup {
		files := make([]*scan.File, 0, 16)
		collect(n, &files)
		if len(files) > 0 {
			*out = append(*out, lay.makeItem(path+"/", files, true))
		}
		return
	}

	if len(n.files) > 0 {
		direct := append([]*scan.File(nil), n.files...)
		sort.Slice(direct, func(i, j int) bool { return direct[i].Path < direct[j].Path })
		var run []*scan.File
		var runSize int64
		flush := func() {
			if len(run) == 0 {
				return
			}
			name := run[0].Path
			dir := len(run) > 1
			if dir {
				name = path + "/[" + filepath.Base(run[0].Path) + " .. " + filepath.Base(run[len(run)-1].Path) + "]"
			}
			*out = append(*out, lay.makeItem(name, run, dir))
			run, runSize = nil, 0
		}
		for _, f := range direct {
			if runSize+f.Size > maxGroup && len(run) > 0 {
				flush()
			}
			if f.Size > maxGroup {
				*out = append(*out, lay.makeItem(f.Path, []*scan.File{f}, false))
				continue
			}
			run = append(run, f)
			runSize += f.Size
		}
		flush()
	}

	// siblings merge into runs, or a fanout tree gives an item per leaf (DESIGN §4.1)
	names := make([]string, 0, len(n.children))
	for name := range n.children {
		names = append(names, name)
	}
	sort.Strings(names)

	var run []*node
	var runSize int64
	flushRun := func() {
		if len(run) == 0 {
			return
		}
		files := make([]*scan.File, 0, 16)
		for _, c := range run {
			collect(c, &files)
		}
		name := path + "/" + run[0].name + "/"
		if len(run) > 1 {
			name = path + "/[" + run[0].name + " .. " + run[len(run)-1].name + "]/"
		}
		*out = append(*out, lay.makeItem(name, files, true))
		run, runSize = nil, 0
	}
	for _, name := range names {
		c := n.children[name]
		if c.size > maxGroup {
			flushRun() // a run spanning this child would be named for a range it does not hold
			emit(c, path+"/"+name, maxGroup, lay, out)
			continue
		}
		if runSize+c.size > maxGroup {
			flushRun()
		}
		run = append(run, c)
		runSize += c.size
	}
	flushRun()
}

func collect(n *node, out *[]*scan.File) {
	*out = append(*out, n.files...)
	names := make([]string, 0, len(n.children))
	for name := range n.children {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		collect(n.children[name], out)
	}
}
