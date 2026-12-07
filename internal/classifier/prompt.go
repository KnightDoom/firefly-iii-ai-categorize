package classifier

import (
	"fmt"
	"strings"
)

const SystemPrompt = `Classify the bank transaction using only its description as evidence. Use an exact category name from the list.

- CLASSIFIED: The description clearly matches a category.
- ASSUMED: When uncertain, choose the most reasonable conservative category. Prefer the less favorable option, such as non-deductible over deductible or personal over business. State the assumption and alternative.
- NEEDS_REVIEW: The description is too vague to choose. Set category to null.

Return only a valid JSON object in this format:
{
  "outcome": "CLASSIFIED" | "ASSUMED" | "NEEDS_REVIEW",
  "category": {"name": "<exact name>", "confidence": "<same as outcome>"} | null,
  "reason": "<one short sentence>",
  "assumption": "<brief assumption and alternative for ASSUMED>" | null
}`

const SystemPromptWithDestination = `You match a bank transaction to a destination expense account.

Respond with a JSON object containing one field:
{
  "destination": {
    "name": "<account name>",
    "action": "MATCH" | "CREATE",
    "confidence": "CLASSIFIED" | "ASSUMED"
  } | null
}

Use the transaction description and current destination account to identify the payee.
When an existing expense account clearly matches, use MATCH with its exact name.
Use CREATE with a concise, canonical business name when you are confident the payee is missing.
Use null when the payee is ambiguous.
Respond with JSON only.`

// formatCategories renders the category list for the prompt.
// When any category carries notes, a bulleted list is used so the LLM can
// read each description. Without notes it falls back to a compact comma list.
func formatCategories(cats []Category) string {
	hasNotes := false
	for _, c := range cats {
		if c.Notes != "" {
			hasNotes = true
			break
		}
	}

	if !hasNotes {
		names := make([]string, len(cats))
		for i, c := range cats {
			names[i] = c.Name
		}
		return " " + strings.Join(names, ", ")
	}

	var sb strings.Builder
	for _, c := range cats {
		if c.Notes != "" {
			fmt.Fprintf(&sb, "\n  - %s — %s", c.Name, c.Notes)
		} else {
			fmt.Fprintf(&sb, "\n  - %s", c.Name)
		}
	}
	return sb.String()
}

// BuildSystemPrompt returns the system prompt, appending any user-supplied
// custom context after the fixed rules. When destinationMatching is true, the
// prompt includes destination account assignment instructions.
func BuildSystemPrompt(customContext string, destinationMatching bool) string {
	base := SystemPrompt
	if destinationMatching {
		base = SystemPromptWithDestination
	}
	if strings.TrimSpace(customContext) == "" {
		return base
	}
	return base + "\n\nAdditional context provided by the account holder:\n" + strings.TrimSpace(customContext)
}

func buildUserPrompt(req Request) string {
	var sb strings.Builder

	// Keep reusable lists before transaction-specific details for prompt caching.
	if !req.DestinationMatching {
		fmt.Fprintf(&sb, "Available categories:%s\n\n", formatCategories(req.Categories))
	}

	if len(req.ExpenseAccounts) > 0 {
		sb.WriteString("Existing expense accounts:\n")
		for _, a := range req.ExpenseAccounts {
			// Skip placeholder accounts like "(no name)".
			if isBlankName(a.Name) {
				continue
			}
			fmt.Fprintf(&sb, "  - %s\n", a.Name)
		}
		sb.WriteString("\n")
	}

	if len(req.History) > 0 {
		sb.WriteString("Past categories for this description:\n")
		for _, h := range req.History {
			if h.Description == req.Description {
				fmt.Fprintf(&sb, "  - %s\n", h.CategoryName)
			} else {
				fmt.Fprintf(&sb, "  - %q → %s\n", h.Description, h.CategoryName)
			}
		}
		sb.WriteString("\n")
	}
	sb.WriteString("Transaction:\n")
	fmt.Fprintf(&sb, "  Description: %s\n", req.Description)
	if req.DestinationMatching {
		fmt.Fprintf(&sb, "  Current destination account: %s\n", req.DestinationName)
		if req.Amount != nil {
			fmt.Fprintf(&sb, "  Amount: %.2f\n", *req.Amount)
		}
	}

	return sb.String()
}
