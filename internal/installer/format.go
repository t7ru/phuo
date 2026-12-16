package installer

import (
	"cmp"
	"fmt"
	"strings"

	"github.com/t7ru/phuo/internal/spec"
)

func guessKey(s spec.Spec) string {
	if s.Skin {
		return "skins/" + s.Name
	}
	return "extensions/" + s.Name
}

func keyName(key string) string {
	_, name, _ := strings.Cut(key, "/")
	return name
}

func keyType(key string) string {
	typ, _, _ := strings.Cut(key, "/")
	return typ
}

func stripAlias(s spec.Spec) string {
	str := s.String()
	if s.Name != "" {
		if rest, ok := strings.CutPrefix(str, s.Name+"@"); ok {
			return rest
		}
		if rest, ok := strings.CutPrefix(str, "skin:"+s.Name+"@"); ok {
			return "skin:" + rest
		}
	}
	return str
}

func registrySpec(s spec.Spec) string {
	s.Name, s.Skin = "", false
	return s.String()
}

func lockSpecFor(sp spec.Spec) string {
	if sp.Kind == spec.Registry {
		return registrySpec(sp)
	}
	return stripAlias(sp)
}

func exactValue(it *workItem) string {
	if it.res.Spec.Kind == spec.Registry || it.spec.Kind == spec.Registry {
		ref := it.res.Ref
		if ref == "" {
			ref = "*"
		}
		return ref + "#" + it.res.SHA
	}
	base := stripAlias(it.spec)
	if it.res.SHA == "" {
		return base
	}
	if _, _, ok := strings.Cut(base, "#"); ok {
		return base
	}
	return base + "#" + it.res.SHA
}

func formatAddLine(it *workItem) string {
	sha7 := shortSHA(it.res.SHA)
	ref := it.res.Ref
	if ref == "" {
		ref = "*"
	}
	meta := sha7
	if !it.res.Date.IsZero() {
		meta += ", " + it.res.Date.UTC().Format("2006-01-02")
	}
	line := fmt.Sprintf(" + %s@%s (%s)", it.res.Name, ref, meta)
	if !it.direct && len(it.requirers) > 0 {
		line += "   <- required by " + strings.Join(it.requirers, ", ")
	}
	return line
}

func formatUpdateLine(it *workItem) string {
	line := fmt.Sprintf(" ↑ %s %s -> %s", it.res.Name, cmp.Or(shortSHA(it.fromSHA), it.res.Ref), shortSHA(it.res.SHA))
	if len(it.requirers) > 0 {
		line += "   <- required by " + strings.Join(it.requirers, ", ")
	}
	return line
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

func countMsg(exts, skins int) string {
	var parts []string
	if exts > 0 {
		if exts == 1 {
			parts = append(parts, "1 extension")
		} else {
			parts = append(parts, fmt.Sprintf("%d extensions", exts))
		}
	}
	if skins > 0 {
		if skins == 1 {
			parts = append(parts, "1 skin")
		} else {
			parts = append(parts, fmt.Sprintf("%d skins", skins))
		}
	}
	if len(parts) == 0 {
		return "0 packages"
	}
	return strings.Join(parts, ", ")
}
