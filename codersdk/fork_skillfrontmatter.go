package codersdk

// This file is fork code.

// ForkSplitSkillFrontmatter exposes the skill front-matter split to the
// parser of agent definitions in codersdk/workspacesdk.
func ForkSplitSkillFrontmatter(content string) (frontmatter map[string]any, body string, err error) {
	return splitSkillFrontmatter(content)
}
