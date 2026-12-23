package internal

import (
	"slices"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	tableast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

const (
	outlineIndentUnit      = "\t" // one tab per indent level, matching Logseq's native format
	outlineBullet          = "-"
	outlineOrderedListProp = "logseq.order-list-type:: number"
	// Continuations (including block properties) start two spaces past the tabs.
	outlineContinuationSpaces = "  "
)

// OutlineOptions configures the flat-Markdown-to-outline conversion.
type OutlineOptions struct {
	// KeepBreaks preserves blank lines between blocks as empty "- " bullet lines.
	KeepBreaks bool
}

// outlineLine formats a single outline bullet at the given nesting level.
func outlineLine(level int, lineText string) string {
	return strings.Repeat(outlineIndentUnit, level) + outlineBullet + " " + lineText + "\n"
}

// stripFrontmatter splits YAML frontmatter from the body.
// If the input starts with "---\n" and contains a closing "\n---\n",
// the frontmatter (including fences) is returned separately from the body.
// This must run before goldmark sees the input so that "---" is not parsed
// as a thematic break or setext heading underline.
func stripFrontmatter(input string) (string, string) {
	const fence = "---\n"

	if !strings.HasPrefix(input, fence) {
		return "", input
	}

	rest := input[len(fence):]

	inner, after, found := strings.Cut(rest, "\n---\n")
	if !found {
		return "", input
	}

	// frontmatter includes both fences
	return fence + inner + "\n---\n", after
}

// FlatMarkdownToOutline converts flat Markdown to a Logseq bullet outline.
// It strips YAML frontmatter before parsing and prepends it unchanged to the result.
// It is idempotent: if the conversion is a no-op, the original input is returned.
func FlatMarkdownToOutline(input string, opts OutlineOptions) string {
	frontmatter, body := stripFrontmatter(input)
	result := frontmatter + convertOnce(body, opts)

	// Idempotency: if the result is identical to the input, return the original.
	if result == input {
		return input
	}

	return result
}

// converter walks the goldmark AST and builds the outline string.
type converter struct {
	source       []byte
	currentLevel int
	sb           strings.Builder
	keepBreaks   bool
	tableLines   outlineTableLines
}

// convertOnce parses and converts a Markdown body (without frontmatter) to outline form.
func convertOnce(body string, opts OutlineOptions) string {
	source := []byte(body)
	reader := text.NewReader(source)
	tableLines := make(outlineTableLines)
	md := goldmark.DefaultParser()

	const tablePriority = 200 // same priority as Goldmark's table extension
	md.AddOptions(parser.WithParagraphTransformers(util.Prioritized(tableLines, tablePriority)))
	doc := md.Parse(reader)

	conv := &converter{ //nolint:exhaustruct_v5
		source:     source,
		keepBreaks: opts.KeepBreaks,
		tableLines: tableLines,
	}

	_ = ast.Walk(doc, conv.walk)

	return conv.sb.String()
}

// outlineTableLines retains the source lines that Goldmark's table transformer
// consumes, including the delimiter and syntax that cell nodes do not retain.
type outlineTableLines map[ast.Node][]text.Segment

// Transform recognizes tables using Goldmark and saves their original lines.
func (t outlineTableLines) Transform(node *ast.Paragraph, reader text.Reader, ctx parser.Context) {
	const minTableLines = 2 // header and delimiter

	lines := node.Lines()
	if lines.Len() < minTableLines {
		return
	}

	original := slices.Clone(lines.Sliced(0, lines.Len()))
	parent, previous := node.Parent(), node.PreviousSibling()
	extension.NewTableParagraphTransformer().Transform(node, reader, ctx)

	var candidate ast.Node

	switch {
	case node.Parent() != nil:
		candidate = node.NextSibling()
	case previous != nil:
		candidate = previous.NextSibling()
	default:
		candidate = parent.FirstChild()
	}

	if table, ok := candidate.(*tableast.Table); ok {
		for idx, line := range original {
			if line.Start == table.Pos() {
				t[table] = original[idx:]
				table.SetBlankPreviousLines(idx == 0 && node.HasBlankPreviousLines())

				return
			}
		}
	}
}

// walk is the goldmark AST visitor function.
//
//nolint:cyclop
func (c *converter) walk(node ast.Node, entering bool) (ast.WalkStatus, error) {
	switch node.Kind() {
	case ast.KindHeading:
		if entering {
			heading := node.(*ast.Heading) //nolint:forcetypeassert

			c.writeBlankBefore(node)

			c.currentLevel = heading.Level
			hashes := strings.Repeat("#", heading.Level)
			headingText := c.inlineText(node)
			c.sb.WriteString(outlineLine(heading.Level-1, hashes+" "+headingText))

			return ast.WalkSkipChildren, nil
		}

	case ast.KindParagraph:
		if entering {
			c.writeBlankBefore(node)

			paraText := c.inlineText(node)

			for line := range strings.SplitSeq(strings.TrimRight(paraText, "\n"), "\n") {
				if line != "" {
					c.sb.WriteString(outlineLine(c.currentLevel, line))
				}
			}

			return ast.WalkSkipChildren, nil
		}

	case tableast.KindTable:
		if entering {
			c.writeBlankBefore(node)

			c.writeTable(c.tableLines[node], false)

			return ast.WalkSkipChildren, nil
		}

	case ast.KindList:
		// Lists do not emit their own bullets; only list items do.
		if entering {
			c.writeBlankBefore(node)
		}

	case ast.KindListItem:
		if entering {
			list := node.Parent().(*ast.List) //nolint:forcetypeassert
			c.handleListItem(node, list.IsOrdered())

			return ast.WalkSkipChildren, nil
		}

	case ast.KindThematicBreak:
		if entering {
			c.sb.WriteString("---\n")
		}
	}

	return ast.WalkContinue, nil
}

func (c *converter) writeBlankBefore(node ast.Node) {
	if c.keepBreaks && node.HasBlankPreviousLines() {
		c.sb.WriteString(outlineLine(c.currentLevel, ""))
	}
}

// handleListItem emits the list item text and manages level for nested lists.
// isOrdered indicates whether the parent list is an ordered list; when true, the
// Logseq block property "logseq.order-list-type:: number" is written after the bullet
// as a plain indented line (no "- " prefix).
//
// On re-parse the converted output uses unordered "-" bullets, so isOrdered is false.
// The property line appears as a soft-line-break continuation inside the TextBlock.
// We detect it directly in itemText to preserve it on re-parse (idempotency).
func (c *converter) handleListItem(node ast.Node, isOrdered bool) {
	firstBlock := listItemBlock(node)
	if firstBlock != nil && firstBlock.Kind() == tableast.KindTable {
		c.writeTable(c.tableLines[firstBlock], isOrdered)
	} else {
		c.writeListItem(c.listItemText(firstBlock), isOrdered)
	}

	c.currentLevel++
	c.writeListChildren(node, firstBlock)
	c.currentLevel--
}

// writeListItem preserves the ordered-list property on a second conversion.
func (c *converter) writeListItem(itemText string, isOrdered bool) {
	bulletText, _, alreadyHasProp := strings.Cut(itemText, "\n")
	c.sb.WriteString(outlineLine(c.currentLevel, bulletText))

	if isOrdered || alreadyHasProp {
		c.sb.WriteString(c.continuationIndent() + outlineOrderedListProp + "\n")
	}
}

// writeTable puts the header on the bullet and keeps each continuation in the block.
func (c *converter) writeTable(lines []text.Segment, isOrdered bool) {
	if len(lines) == 0 {
		return
	}

	indent := c.continuationIndent()

	var row string

	for idx, line := range lines {
		row = strings.TrimRight(string(line.Value(c.source)), "\r\n")
		if idx == 0 {
			// Extra spaces after a list marker affect Goldmark's continuation indent.
			c.sb.WriteString(outlineLine(c.currentLevel, strings.TrimLeft(row, " \t")))
		} else {
			c.sb.WriteString(indent + row + "\n")
		}
	}

	if isOrdered && row != outlineOrderedListProp {
		c.sb.WriteString(indent + outlineOrderedListProp + "\n")
	}
}

func (c *converter) continuationIndent() string {
	return strings.Repeat(outlineIndentUnit, c.currentLevel) + outlineContinuationSpaces
}

// writeListChildren emits child tables and the first nested list in source order.
func (c *converter) writeListChildren(item, firstBlock ast.Node) {
	wroteList := false

	for child := item.FirstChild(); child != nil; child = child.NextSibling() {
		switch block := child.(type) {
		case *ast.List:
			if !wroteList {
				c.walkNestedList(block)

				wroteList = true
			}
		case *tableast.Table:
			if child != firstBlock {
				c.writeTable(c.tableLines[child], false)
			}
		}
	}
}

// listItemBlock returns the first block used for the bullet text.
func listItemBlock(item ast.Node) ast.Node {
	for child := item.FirstChild(); child != nil; child = child.NextSibling() {
		switch child.Kind() {
		case ast.KindParagraph, ast.KindTextBlock, ast.KindHeading, tableast.KindTable:
			return child
		}
	}

	return nil
}

// listItemText extracts the text of a list item's first text or heading block.
func (c *converter) listItemText(block ast.Node) string {
	if block == nil {
		return ""
	}

	if heading, ok := block.(*ast.Heading); ok {
		hashes := strings.Repeat("#", heading.Level)

		return hashes + " " + strings.TrimRight(c.inlineText(block), "\n")
	}

	return strings.TrimRight(c.inlineText(block), "\n")
}

// walkNestedList recursively processes a nested list and its items.
func (c *converter) walkNestedList(list *ast.List) {
	for item := list.FirstChild(); item != nil; item = item.NextSibling() {
		c.handleListItem(item, list.IsOrdered())
	}
}

// inlineText collects the rendered text of all inline children of a node.
// It replicates the Python LogseqRenderer.render_inner / render_link behavior.
func (c *converter) inlineText(node ast.Node) string {
	var builder strings.Builder

	for child := node.FirstChild(); child != nil; child = child.NextSibling() {
		c.collectInline(child, &builder)
	}

	return builder.String()
}

// collectInline recursively renders inline nodes into builder.
func (c *converter) collectInline(node ast.Node, builder *strings.Builder) {
	switch node.Kind() {
	case ast.KindText:
		textNode := node.(*ast.Text) //nolint:forcetypeassert
		builder.Write(textNode.Value(c.source))

		if textNode.SoftLineBreak() {
			builder.WriteByte('\n')
		}

	case ast.KindLink:
		linkNode := node.(*ast.Link) //nolint:forcetypeassert

		builder.WriteByte('[')

		// Render link text from children.
		for child := node.FirstChild(); child != nil; child = child.NextSibling() {
			c.collectInline(child, builder)
		}

		builder.WriteString("](")
		builder.Write(linkNode.Destination)
		builder.WriteByte(')')

	default:
		// For all other inline nodes (strong, emphasis, code, etc.) render children.
		for child := node.FirstChild(); child != nil; child = child.NextSibling() {
			c.collectInline(child, builder)
		}
	}
}
