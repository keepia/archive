#!/bin/sh
# Collects the licence and NOTICE files of what the image ships and fails on a
# licence outside the allow list (#672, part 2). The Dockerfile runs the npm
# mode in its web stage and the go mode in its build stage; the final stage
# copies the result to /usr/share/doc/archivum/licenses/. No network.
#
# Usage:
#   scripts/licenses.sh go BINARY PACKAGES OUTDIR
#       The modules linked into BINARY (`go version -m`), each from its folder
#       in $(go env GOMODCACHE), into OUTDIR/go/<module>@<version>/, and the
#       Go distribution's LICENSE (and PATENTS) from $(go env GOROOT) into
#       OUTDIR/go/go@<go version>/. Go modules carry no licence metadata, so
#       each licence file is matched against key sentences of the known
#       texts (case, punctuation and whitespace ignored).
#       PACKAGES lists the packages linked into BINARY, one "module package"
#       per line, from `go list -deps -f '{{with .Module}}{{.Path}}
#       {{$.ImportPath}}{{end}}'` with the build's GOOS, GOARCH and
#       CGO_ENABLED (empty lines, the standard library's, are skipped). Some
#       modules keep a licence of other authors in the folder of one of their
#       packages (github.com/go-webauthn/x: crypto/secp256k1/LICENSE, ISC;
#       revoke/LICENSE, BSD-2-Clause). So besides the module root, the folder
#       of every linked package and each folder between it and the root are
#       read too, each on its own (not below it), and their files land under
#       the same relative path (OUTDIR/go/<module>@<version>/revoke/LICENSE).
#       Folders of packages that are not linked are not read: their licences
#       are not in the binary (go-webauthn/x: crypto/blake256/LICENSE), and
#       neither is testdata/, which Go never builds. The modules in PACKAGES
#       must be exactly those of BINARY. The standard library's own nested
#       licence files are not read: those of linked packages
#       (vendor/golang.org/x/...) repeat the Go distribution's LICENSE.
#   scripts/licenses.sh npm JSON OUTDIR
#       The packages in JSON, the output of `pnpm licenses list --prod
#       --json` (an object keyed by licence; each entry has name, license and
#       the parallel arrays versions and paths), into
#       OUTDIR/npm/<package>@<version>/. The licence is the SPDX expression
#       pnpm reports: for OR one allowed alternative is enough, for AND every
#       part must be allowed. One exception: packages in the @pklnx/ scope
#       are the project's own software (same licensor), not third-party
#       software; their declared licence is recorded as it is, not judged
#       against the allow list, and their licence files are copied like any
#       other package's (coordinator decision on #674). Needs node (present
#       wherever pnpm runs) to read the JSON.
#
# Copied per module or package: the files whose names start with LICENSE,
# LICENCE, COPYING, NOTICE, PATENTS, THIRD_PARTY_NOTICES or BRAND_ASSETS
# (any case; the pklnx design system keeps the licences of what it builds on
# in THIRD_PARTY_NOTICES.md and the terms of the archivum marks it ships in
# BRAND-ASSETS.md, so the image carries both),
# except source files (github.com/jackc/pgx/v5: pgproto3/notice_response.go).
# Each module and package needs at least one LICENSE, LICENCE or COPYING
# file.
#
# Exit status: 0 all allowed; 1 a licence is not on the allow list, is
# unknown, or a licence file is missing (each one is named); 2 usage or
# input errors.
set -eu

# The allow list (plan of #672, coordinator decision 10). Anything else fails
# the build, MPL-2.0 and every GPL, LGPL, AGPL, SSPL or EUPL variant included,
# until the maintainer decides; do not add a licence here without that
# decision.
allowed='MIT ISC 0BSD BSD-2-Clause BSD-3-Clause Apache-2.0 Zlib Unicode-3.0 Unicode-DFS-2016 CC0-1.0 BlueOak-1.0.0 OFL-1.1'

decision="a new licence needs the maintainer's decision (THIRD_PARTY_NOTICES.md)"

die() {
	echo "licenses: $*" >&2
	exit 2
}

# Failures are counted in a file: most of them happen in subshells
# (pipelines and command substitutions).
failures=$(mktemp)
trap 'rm -f "$failures"' EXIT
fail() {
	echo "licenses: FAIL $*" >&2
	echo x >>"$failures"
}

is_allowed() {
	for a in $allowed; do
		[ "$a" = "$1" ] && return 0
	done
	return 1
}

# kind NAME: licence (LICENSE*, LICENCE*, COPYING*), notice (NOTICE*,
# PATENTS*, THIRD_PARTY_NOTICES*) or other, any case. Source files are other.
kind() {
	case $(printf '%s' "$1" | tr 'A-Z' 'a-z') in
	*.go | *.s | *.c | *.h | *.cc | *.cpp | *.hpp | *.js | *.mjs | *.cjs | *.jsx | *.ts | *.mts | *.cts | *.tsx | *.map | *.py | *.rs | *.java | *.sh) echo other ;;
	licen[cs]e* | copying*) echo licence ;;
	notice* | patents* | third?party?notices* | brand?assets*) echo notice ;;
	*) echo other ;;
	esac
}

# copy_files SRC DEST: copies the licence and notice files of SRC (not those
# of its subfolders); prints the number of licence files among them.
copy_files() {
	n=0
	for p in "$1"/*; do
		[ -f "$p" ] || continue
		f=${p##*/}
		k=$(kind "$f")
		[ "$k" != other ] || continue
		mkdir -p "$2"
		cp "$p" "$2/$f"
		[ "$k" != licence ] || n=$((n + 1))
	done
	echo "$n"
}

# classify FILE: the licences whose key sentences FILE contains, separated by
# spaces (nothing when it matches no known text). Copyleft titles come out as
# GPL, LGPL, AGPL, MPL, SSPL, EUPL, so they fail as not allowed.
classify() {
	t=" $(tr 'A-Z' 'a-z' <"$1" | tr -c 'a-z0-9' ' ' | tr -s ' ') "
	ids=
	has() {
		case $t in *" $1 "*) return 0 ;; esac
		return 1
	}
	if has 'permission is hereby granted free of charge to any person obtaining a copy of this software' &&
		has 'the above copyright notice and this permission notice shall be included in all copies or substantial portions of the software'; then
		ids="$ids MIT"
	fi
	if has 'redistribution and use in source and binary forms with or without modification are permitted provided that the following conditions are met'; then
		if has 'all advertising materials mentioning features or use of this software'; then
			ids="$ids BSD-4-Clause"
		elif has 'neither the name'; then
			ids="$ids BSD-3-Clause"
		else
			ids="$ids BSD-2-Clause"
		fi
	fi
	# The full text, or the standard notice that points to it (go.yaml.in/yaml
	# has the notice for its Apache-2.0 files next to the MIT text).
	if { has 'apache license version 2 0 january 2004' &&
		has 'terms and conditions for use reproduction and distribution'; } ||
		has 'licensed under the apache license version 2 0 the license you may not use this file except in compliance with the license'; then
		ids="$ids Apache-2.0"
	fi
	if has 'distribute this software for any purpose with or without fee is hereby granted provided that the above copyright notice and this permission notice appear in all copies'; then
		ids="$ids ISC"
	elif has 'distribute this software for any purpose with or without fee is hereby granted the software is provided as is'; then
		ids="$ids 0BSD"
	fi
	if has 'altered source versions must be plainly marked as such and must not be misrepresented as being the original software' &&
		has 'this notice may not be removed or altered from any source distribution'; then
		ids="$ids Zlib"
	fi
	has 'unicode license v3' && ids="$ids Unicode-3.0"
	has 'unicode inc license agreement data files and software' && ids="$ids Unicode-DFS-2016"
	has 'creative commons' && has 'cc0 1 0 universal' && ids="$ids CC0-1.0"
	has 'blue oak model license' && has 'version 1 0 0' && ids="$ids BlueOak-1.0.0"
	has 'sil open font license version 1 1' && ids="$ids OFL-1.1"
	# Copyleft and source-available titles. The LGPL text names the GPL too.
	has 'gnu general public license' && ids="$ids GPL"
	if has 'gnu lesser general public license' || has 'gnu library general public license'; then
		ids="$ids LGPL"
	fi
	has 'gnu affero general public license' && ids="$ids AGPL"
	has 'mozilla public license' && ids="$ids MPL"
	has 'server side public license' && ids="$ids SSPL"
	if has 'european union public licence' || has 'european union public license'; then
		ids="$ids EUPL"
	fi
	has 'commons clause' && ids="$ids Commons-Clause"
	echo "${ids# }"
}

# check_text WHAT FILE [NAME]: classifies FILE and fails unless every licence
# found is allowed; prints what it found. NAME (default: the file name) names
# the file in messages.
check_text() {
	ids=$(classify "$2")
	name=${3:-${2##*/}}
	if [ -z "$ids" ]; then
		fail "$1 ($name): unknown licence text (matches no text of the allow list); $decision"
		echo unknown
		return
	fi
	for id in $ids; do
		is_allowed "$id" || fail "$1 ($name): $id is not on the allow list; $decision"
	done
	echo "$ids"
}

# check_dir WHAT DIR [PREFIX]: checks the licence files copied to DIR (not
# those of its subfolders); prints what it found. PREFIX goes before the file
# names in messages.
check_dir() {
	found=
	for p in "$2"/*; do
		[ -f "$p" ] && [ "$(kind "${p##*/}")" = licence ] || continue
		found="$found $(check_text "$1" "$p" "${3:-}${p##*/}")"
	done
	echo "${found# }"
}

# Escapes a module path or version as the module cache does: an uppercase
# letter becomes ! and its lowercase.
escape() {
	printf '%s' "$1" | sed 's/[A-Z]/!&/g' | tr 'A-Z' 'a-z'
}

# collect_go WHAT SRC DEST [DIRS]: copies and checks the licence files of SRC
# and of its subfolders DIRS (relative paths, one per line), each of those
# into the same relative path under DEST. A subfolder needs no licence file
# of its own (the module root's covers it).
collect_go() {
	n=$(copy_files "$2" "$3")
	if [ "$n" -eq 0 ]; then
		fail "$1: no licence file (LICENSE*, LICENCE*, COPYING*) in its module folder; $decision"
		return
	fi
	found=" $(check_dir "$1" "$3")"
	for rel in ${4:-}; do
		if [ ! -d "$2/$rel" ]; then
			fail "$1: the folder $rel of a linked package is missing in the module folder"
			continue
		fi
		[ "$(copy_files "$2/$rel" "$3/$rel")" -gt 0 ] || continue
		found="$found; $rel: $(check_dir "$1" "$3/$rel" "$rel/")"
	done
	echo "$1:$found"
}

go_mode() {
	bin=$1 pkgs=$2 out=$3
	[ -f "$bin" ] || die "go: no such binary: $bin"
	[ -f "$pkgs" ] || die "go: no such package list: $pkgs"
	info=$(go version -m "$bin") || die "go: go version -m $bin failed"
	modcache=$(go env GOMODCACHE)
	goroot=$(go env GOROOT)
	[ -n "$modcache" ] && [ -d "$modcache" ] || die "go: no module cache ($modcache)"
	gover=$(printf '%s\n' "$info" | sed -n '1s/^.*: *//p')
	case $gover in go[0-9]*) ;; *) die "go: no Go version in go version -m output" ;; esac
	rm -rf "$out/go"
	mkdir -p "$out/go"
	# One line per linked module: module, version, and the module and
	# version its files come from (a => line replaces the dep before it; a
	# replacement by a local folder has no version and is not supported).
	mods=$(printf '%s\n' "$info" | awk -F '\t' '
		function flush() { if (m != "") print m "\t" v "\t" rm "\t" rv; m = "" }
		$2 == "dep" { flush(); m = $3; v = $4; rm = $3; rv = $4; next }
		$2 == "=>" && m != "" { rm = $3; rv = $4; if (rv == "") rv = "-"; next }
		END { flush() }')
	[ -n "$mods" ] || die "go: $bin lists no dependencies"
	main=$(printf '%s\n' "$info" | awk -F '\t' '$2 == "mod" { print $3; exit }')
	# The subfolders to read, "module<TAB>folder" per line: each linked
	# package's folder below its module root and the folders between, once.
	# A module of PACKAGES that is not in the binary, or a package outside
	# its module's path, is a mismatch.
	dirs=$(printf '%s\n' "$mods" | awk -F '\t' -v main="$main" -v list="$pkgs" '
		{ inbin[$1] = 1 }
		END {
			while ((getline line < list) > 0) {
				if (line == "") continue
				if (split(line, f, " ") != 2) { print "!bad\t" line; continue }
				m = f[1]; p = f[2]
				if (m == main) continue
				if (!(m in inbin)) { print "!notinbin\t" m; continue }
				linked[m] = 1
				if (p == m) continue
				if (index(p, m "/") != 1) { print "!outside\t" p; continue }
				rel = substr(p, length(m) + 2)
				while (rel != "") {
					if (!((m, rel) in seen)) { seen[m, rel] = 1; print m "\t" rel }
					if (index(rel, "/") == 0) break
					sub(/\/[^\/]*$/, "", rel)
				}
			}
			for (m in inbin) if (!(m in linked)) print "!nopkg\t" m
		}' | sort)
	tab=$(printf '\t')
	bad=$(printf '%s\n' "$dirs" | sed -n 's/^!//p')
	if [ -n "$bad" ]; then
		printf '%s\n' "$bad" | while IFS=$tab read -r why x; do
			case $why in
			bad) fail "go: $pkgs: not a \"module package\" line: $x" ;;
			notinbin) fail "go: $pkgs lists packages of $x, which is not in $bin; make the list with the build's settings" ;;
			outside) fail "go: $pkgs: the package $x is outside its module's path" ;;
			nopkg) fail "go: $pkgs lists no package of $x, which is in $bin; make the list with the build's settings" ;;
			esac
		done
	fi
	printf '%s\n' "$mods" | while IFS=$tab read -r m v rm rv; do
		if [ "$rv" = "-" ]; then
			fail "$m@$v: replaced by the local folder $rm, which has no module cache entry; $decision"
			continue
		fi
		dir=$modcache/$(escape "$rm")@$(escape "$rv")
		if [ ! -d "$dir" ]; then
			fail "$m@$v: not in the module cache ($dir); run go mod download"
			continue
		fi
		collect_go "$m@$v" "$dir" "$out/go/$m@$v" \
			"$(printf '%s\n' "$dirs" | awk -F '\t' -v m="$m" '$1 == m { print $2 }')"
	done
	collect_go "go@$gover" "$goroot" "$out/go/go@$gover"
}

# spdx EXPR: allowed, denied (a valid expression with a part outside the
# allow list; the parts follow) or unknown (no SPDX expression). AND binds
# more tightly than OR; WITH (an exception) makes its part not allowed.
spdx() {
	printf '%s\n' "$1" | awk -v allowed="$allowed" '
		function peek() { return pos <= n ? tok[pos] : "" }
		function ident(s) { return s ~ /^[A-Za-z0-9][A-Za-z0-9.+-]*$/ && s !~ /^(AND|OR|WITH)$/ }
		# Each returns 1 (allowed) or 0 (not allowed); bad = 1 on a syntax error.
		function expr(   r, x) {
			r = term()
			while (peek() == "OR") { pos++; x = term(); r = r || x }
			return r
		}
		function term(   r, x) {
			r = factor()
			while (peek() == "AND") { pos++; x = factor(); r = r && x }
			return r
		}
		function factor(   r, t) {
			t = peek()
			if (t == "(") {
				pos++; r = expr()
				if (peek() != ")") { bad = 1; return 0 }
				pos++
			} else if (ident(t)) {
				pos++
				r = (tolower(t) in ok)
				if (!r) denied = denied " " t
				if (peek() == "WITH") {
					pos++
					if (!ident(peek())) { bad = 1; return 0 }
					denied = denied " " t " WITH " peek()
					pos++; r = 0
				}
			} else { bad = 1; return 0 }
			return r
		}
		{
			s = $0
			gsub(/\(/, " ( ", s); gsub(/\)/, " ) ", s)
			n = split(s, tok, /[ \t]+/)
			# split keeps empty fields at the ends
			m = 0
			for (i = 1; i <= n; i++) if (tok[i] != "") t2[++m] = tok[i]
			n = m
			for (i = 1; i <= n; i++) tok[i] = t2[i]
			k = split(allowed, al, " ")
			for (i = 1; i <= k; i++) ok[tolower(al[i])] = 1
			if (n == 0 || tolower($0) ~ /^ *(unknown|unlicensed|see licen[cs]e in)/) { print "unknown"; exit }
			pos = 1; bad = 0; denied = ""
			r = expr()
			if (bad || pos <= n) print "unknown"
			else if (r) print "allowed"
			else print "denied" denied
		}'
}

npm_mode() {
	json=$1 out=$2
	[ -f "$json" ] || die "npm: no such file: $json"
	command -v node >/dev/null || die "npm: node is needed to read $json"
	# name, version, path and licence per line; tabs and newlines in the
	# licence become spaces. The licence comes last: read merges adjacent
	# tabs, so an empty field anywhere else would shift the others.
	rows=$(node -e '
		const d = JSON.parse(require("fs").readFileSync(process.argv[1], "utf8"));
		if (d === null || typeof d !== "object" || Array.isArray(d)) throw new Error("not an object keyed by licence");
		const clean = (s) => String(s).replace(/[\t\r\n]+/g, " ");
		for (const [key, list] of Object.entries(d)) {
			if (!Array.isArray(list)) throw new Error("entry " + key + " is not a list");
			for (const p of list) {
				const vs = p.versions, ps = p.paths;
				if (typeof p.name !== "string" || !Array.isArray(vs) || !Array.isArray(ps) || vs.length !== ps.length || vs.length === 0)
					throw new Error("unexpected package entry: " + JSON.stringify(p));
				const lic = p.license === undefined || p.license === null ? "" : clean(p.license);
				vs.forEach((v, i) => console.log([p.name, clean(v), ps[i], lic].join("\t")));
			}
		}' "$json") || die "npm: cannot read $json as pnpm licenses list --json output"
	[ -n "$rows" ] || die "npm: $json lists no packages"
	rm -rf "$out/npm"
	mkdir -p "$out/npm"
	tab=$(printf '\t')
	printf '%s\n' "$rows" | while IFS=$tab read -r name version path lic; do
		what="$name@$version"
		# The project's own packages: exactly the @pklnx/ scope (not
		# @pklnx-x/ or pklnx/).
		own=no
		case $name in @pklnx/?*) own=yes ;; esac
		if [ "$own" = yes ]; then
			verdict=allowed
		else
			verdict=$(spdx "$lic")
		fi
		case $verdict in
		allowed) ;;
		denied*) fail "$what: ${verdict#denied } is not on the allow list (licence: $lic); $decision" ;;
		*) fail "$what: unknown licence '$lic' (not an SPDX expression); $decision" ;;
		esac
		if [ ! -d "$path" ]; then
			fail "$what: package folder $path is missing"
			continue
		fi
		n=$(copy_files "$path" "$out/npm/$what")
		[ "$n" -gt 0 ] || fail "$what: no licence file (LICENSE*, LICENCE*, COPYING*) in the package; $decision"
		if [ "$own" = yes ]; then
			echo "$what: own package (@pklnx/ scope), not judged against the allow list; declared licence '$lic'"
		else
			echo "$what: $lic"
		fi
	done
}

usage="usage: licenses.sh go BINARY PACKAGES OUTDIR | licenses.sh npm JSON OUTDIR"
[ $# -ge 1 ] || die "$usage"
case $1 in
go) [ $# -eq 4 ] || die "$usage"; go_mode "$2" "$3" "$4" ;;
npm) [ $# -eq 3 ] || die "$usage"; npm_mode "$2" "$3" ;;
*) die "unknown mode $1 (go or npm)" ;;
esac
if [ -s "$failures" ]; then
	echo "licenses: $(wc -l <"$failures" | tr -d ' ') failure(s); allowed: $allowed" >&2
	exit 1
fi
