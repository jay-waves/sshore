package wsl

import "strings"

// WithEnvironment forwards selected Windows variables through WSLENV.
// pathVariables are translated between Windows and Linux path formats.
func WithEnvironment(source, variables, pathVariables []string) []string {
	if len(variables)+len(pathVariables) == 0 {
		return source
	}
	wanted := make(map[string]bool, len(variables)+len(pathVariables))
	for _, name := range variables {
		wanted[name] = false
	}
	for _, name := range pathVariables {
		wanted[name] = true
	}

	var entries []string
	wslEnvIndex := -1
	for i, item := range source {
		key, value, ok := strings.Cut(item, "=")
		if ok && strings.EqualFold(key, "WSLENV") {
			wslEnvIndex = i
			entries = strings.Split(value, ":")
			break
		}
	}

	seen := make(map[string]bool, len(wanted))
	for i, entry := range entries {
		name, flags, hasFlags := strings.Cut(entry, "/")
		path, ok := wanted[name]
		if !ok {
			continue
		}
		flagSet := make(map[rune]bool)
		if hasFlags {
			for _, flag := range flags {
				if flag != 'w' {
					flagSet[flag] = true
				}
			}
		}
		flagSet['u'] = true
		if path {
			flagSet['p'] = true
		}
		ordered := make([]rune, 0, len(flagSet))
		for _, flag := range []rune{'l', 'p', 'u'} {
			if flagSet[flag] {
				ordered = append(ordered, flag)
			}
		}
		entry = name
		if len(ordered) > 0 {
			entry += "/" + string(ordered)
		}
		entries[i] = entry
		seen[name] = true
	}
	for _, name := range append(append([]string(nil), variables...), pathVariables...) {
		if seen[name] {
			continue
		}
		path := wanted[name]
		flags := "/u"
		if path {
			flags = "/pu"
		}
		entries = append(entries, name+flags)
	}
	value := strings.Join(entries, ":")
	result := append([]string(nil), source...)
	if wslEnvIndex >= 0 {
		result[wslEnvIndex] = "WSLENV=" + value
	} else {
		result = append(result, "WSLENV="+value)
	}
	return result
}
