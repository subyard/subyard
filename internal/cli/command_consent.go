package cli

func withoutCommandConsent(arguments []string) []string {
	result := make([]string, 0, len(arguments))
	for index, argument := range arguments {
		if argument == "--" {
			return append(result, arguments[index:]...)
		}
		if argument != "-y" && argument != "--yes" {
			result = append(result, argument)
		}
	}
	return result
}
