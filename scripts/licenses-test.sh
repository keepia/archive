#!/bin/sh
# Tests scripts/licenses.sh with a fake module cache, a fake go (its
# `go version -m` prints the "binary", a text file), fake `go list -deps`
# output and fake `pnpm licenses list --json` output, all in a temporary
# folder. No network.
# Needs node on PATH (the npm mode reads the JSON with it).
#
# Usage: scripts/licenses-test.sh
#   LICENSES_SCRIPT=path  test another copy of the script (for counter-proofs)
set -eu

command -v node >/dev/null || {
	echo "licenses-test: node is required" >&2
	exit 1
}

here=$(cd "$(dirname "$0")" && pwd)
script=${LICENSES_SCRIPT:-$here/licenses.sh}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
failed=0 passed=0

fail() {
	echo "FAIL $1: $2"
	failed=$((failed + 1))
}

ok() {
	echo "ok   $1"
	passed=$((passed + 1))
}

# expect NAME CODE MESSAGE MODE INPUT: runs the script into a fresh output
# folder ($tmp/out); MESSAGE must appear in its output (empty: no check).
# Sets last to 0 when the case passed, else 1; never stops the test.
expect() {
	name=$1 code=$2 msg=$3
	shift 3
	rm -rf "$tmp/out"
	rc=0 last=1
	out=$(PATH="$tmp/bin:$PATH" sh "$script" "$@" "$tmp/out" 2>&1) || rc=$?
	if [ "$rc" != "$code" ]; then
		fail "$name" "exit $rc, want $code: $out"
	elif [ -n "$msg" ] && ! printf '%s\n' "$out" | grep -qF -- "$msg"; then
		fail "$name" "output lacks '$msg': $out"
	else
		ok "$name"
		last=0
	fi
}

# has_file NAME PATH: PATH (under $tmp/out) exists after the last run.
has_file() {
	if [ -f "$tmp/out/$2" ]; then ok "$1"; else fail "$1" "no $2 in the output"; fi
}

# lacks_file NAME PATH: PATH (under $tmp/out) does not exist after the last run.
lacks_file() {
	if [ -e "$tmp/out/$2" ]; then fail "$1" "$2 is in the output"; else ok "$1"; fi
}

# The licence texts, shortened to the sentences the script matches on plus
# some of the rest.
mit='MIT License

Copyright (c) 2020 Example Authors

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction.

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.'
bsd3='Copyright (c) 2009 Example Inc. All rights reserved.

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are
met:

   * Redistributions of source code must retain the above copyright
notice, this list of conditions and the following disclaimer.
   * Neither the name of Example Inc. nor the names of its
contributors may be used to endorse or promote products derived from
this software without specific prior written permission.'
bsd2='Copyright (c) 2014, Example

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are met:

1. Redistributions of source code must retain the above copyright notice.
2. Redistributions in binary form must reproduce the above copyright notice.'
apache='
                                 Apache License
                           Version 2.0, January 2004
                        http://www.apache.org/licenses/

   TERMS AND CONDITIONS FOR USE, REPRODUCTION, AND DISTRIBUTION'
isc='ISC License

Permission to use, copy, modify, and/or distribute this software for any
purpose with or without fee is hereby granted, provided that the above
copyright notice and this permission notice appear in all copies.'
zerobsd='Permission to use, copy, modify, and/or distribute this software for any
purpose with or without fee is hereby granted.

THE SOFTWARE IS PROVIDED "AS IS" AND THE AUTHOR DISCLAIMS ALL WARRANTIES.'
zlib="This software is provided 'as-is', without any express or implied warranty.

2. Altered source versions must be plainly marked as such, and must not be
   misrepresented as being the original software.
3. This notice may not be removed or altered from any source distribution."
ofl='SIL OPEN FONT LICENSE Version 1.1 - 26 February 2007'
gpl='                    GNU GENERAL PUBLIC LICENSE
                       Version 3, 29 June 2007

 Copyright (C) 2007 Free Software Foundation, Inc. <https://fsf.org/>'
lgpl='                   GNU LESSER GENERAL PUBLIC LICENSE
                       Version 3, 29 June 2007'
mpl='Mozilla Public License Version 2.0
=================================='
mit0='MIT No Attribution

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction.'

# A fake go: `go version -m FILE` prints FILE, `go env` the fake folders.
mkdir -p "$tmp/bin" "$tmp/modcache" "$tmp/goroot"
cat >"$tmp/bin/go" <<EOF
#!/bin/sh
case "\$1 \$2" in
"version -m") cat "\$3" ;;
"env GOMODCACHE") echo "$tmp/modcache" ;;
"env GOROOT") echo "$tmp/goroot" ;;
*) echo "fake go: \$*" >&2; exit 2 ;;
esac
EOF
chmod +x "$tmp/bin/go"
printf '%s\n' "$bsd3" >"$tmp/goroot/LICENSE"
printf 'Additional IP Rights Grant (Patents)\n' >"$tmp/goroot/PATENTS"

# mod DIR FILE TEXT: a file of a module folder in the fake cache (DIR is the
# escaped folder name).
mod() {
	mkdir -p "$tmp/modcache/$1"
	printf '%s\n' "$3" >"$tmp/modcache/$1/$2"
}

# bin NAME DEP...: a fake binary listing the deps ("module version", or
# "=> module version" for a replacement of the dep before it), and its
# package list NAME.pkgs (`go list -deps` output): an empty line for the
# standard library, a package of the main module and each dep's root
# package. pkgs NAME LINE... adds lines to it.
bin() {
	f=$tmp/$1
	shift
	{
		echo
		echo 'example.com/app example.com/app/cmd/app'
		for d in "$@"; do
			m=${d%% *}
			[ "$m" = "=>" ] || echo "$m $m"
		done
	} >"$f.pkgs"
	{
		printf '%s: go1.99.1\n' "$f"
		printf '\tpath\texample.com/app/cmd/app\n'
		printf '\tmod\texample.com/app\t(devel)\t\n'
		for d in "$@"; do
			# shellcheck disable=SC2086 # split "module version"
			set -- $d
			if [ "$1" = "=>" ]; then
				printf '\t=>\t%s\t%s\th1:x=\n' "$2" "${3:-}"
			else
				printf '\tdep\t%s\t%s\th1:x=\n' "$1" "$2"
			fi
		done
		printf '\tbuild\tCGO_ENABLED=0\n'
	} >"$f"
}
pkgs() {
	f=$tmp/$1.pkgs
	shift
	printf '%s\n' "$@" >>"$f"
}

mod example.com/mit@v1.0.0 LICENSE "$mit"
mod example.com/bsd3@v1.0.0 LICENSE "$bsd3"
mod example.com/bsd2@v0.0.0-20240101000000-abcdef012345 LICENSE.md "$bsd2"
mod example.com/apache@v2.1.0 LICENSE "$apache"
mod example.com/apache@v2.1.0 NOTICE 'Example Apache project
Copyright 2020 Example authors'
mod example.com/isc@v1.0.0 LICENSE "$isc"
mod example.com/zerobsd@v1.0.0 LICENSE.txt "$zerobsd"
mod example.com/zlib@v1.0.0 COPYING "$zlib"
mod example.com/ofl@v1.0.0 OFL-is-not-a-licence-file-name "$ofl"
mod example.com/ofl@v1.0.0 LICENSE "$ofl"
# Uppercase letters in module paths are escaped in the cache: ! + lowercase.
mod 'github.com/!burnt!sushi/toml@v1.4.0' LICENSE "$mit"
# MIT for some files, the Apache-2.0 notice for the rest (as go.yaml.in/yaml).
mod example.com/dual@v3.0.0 LICENSE "$mit

Licensed under the Apache License, Version 2.0 (the \"License\");
you may not use this file except in compliance with the License."
mod example.com/replacement@v1.2.0 LICENSE "$mit"
mod example.com/gpl@v1.0.0 LICENSE "$gpl"
mod example.com/lgpl@v1.0.0 COPYING.LESSER "$lgpl"
mod example.com/mpl@v1.0.0 LICENSE "$mpl"
mod example.com/mit0@v1.0.0 LICENSE "$mit0"
mod example.com/unknown@v1.0.0 LICENSE 'All rights reserved. Ask us.'
mod example.com/nolicence@v1.0.0 README.md 'No licence here.'
mod example.com/mitplusgpl@v1.0.0 LICENSE "$mit"
mod example.com/mitplusgpl@v1.0.0 COPYING "$gpl"
# Licence files in subfolders (as github.com/go-webauthn/x: its root LICENSE,
# crypto/secp256k1/LICENSE and revoke/LICENSE of other authors in linked
# packages, crypto/blake256/LICENSE in one that is not linked).
mod example.com/nested@v1.0.0 LICENSE "$bsd3"
mod example.com/nested@v1.0.0/sub LICENSE "$isc"
mod example.com/nested@v1.0.0/sub notice_response.go 'package sub // code, not a notice'
mod example.com/nested@v1.0.0/sub/deep doc.go 'package deep'
mod example.com/nested@v1.0.0/sub/testdata LICENSE "$gpl"
mod example.com/nested@v1.0.0/a/b NOTICE 'Notice of a/b'
mod example.com/nested@v1.0.0/a/b/c c.go 'package c'
mod example.com/nested@v1.0.0/notlinked LICENSE "$gpl"
mod example.com/nested@v1.0.0/notlinked/deeper LICENSE 'All rights reserved. Ask us.'
mod example.com/nestedgpl@v1.0.0 LICENSE "$mit"
mod example.com/nestedgpl@v1.0.0/lib COPYING "$gpl"
mod example.com/nestedunknown@v1.0.0 LICENSE "$mit"
mod example.com/nestedunknown@v1.0.0/lib LICENSE.txt 'All rights reserved. Ask us.'
# A package whose folder name is a licence-file name.
mod example.com/dirname@v1.0.0 LICENSE "$mit"
mod example.com/dirname@v1.0.0/licenses LICENSE.txt "$mit"

echo "== go"
bin allowed 'example.com/mit v1.0.0' 'example.com/bsd3 v1.0.0' \
	'example.com/bsd2 v0.0.0-20240101000000-abcdef012345' 'example.com/apache v2.1.0' \
	'example.com/isc v1.0.0' 'example.com/zerobsd v1.0.0' 'example.com/zlib v1.0.0' \
	'example.com/ofl v1.0.0' 'github.com/BurntSushi/toml v1.4.0' 'example.com/dual v3.0.0'
expect "allowed licences pass" 0 "" go "$tmp/allowed" "$tmp/allowed.pkgs"
if [ "$last" -eq 0 ]; then
	expect "MIT is recognised" 0 "example.com/mit@v1.0.0: MIT" go "$tmp/allowed" "$tmp/allowed.pkgs"
	expect "BSD-3-Clause is recognised" 0 "example.com/bsd3@v1.0.0: BSD-3-Clause" go "$tmp/allowed" "$tmp/allowed.pkgs"
	expect "BSD-2-Clause is recognised" 0 ": BSD-2-Clause" go "$tmp/allowed" "$tmp/allowed.pkgs"
	expect "Apache-2.0 is recognised" 0 "example.com/apache@v2.1.0: Apache-2.0" go "$tmp/allowed" "$tmp/allowed.pkgs"
	expect "ISC is recognised" 0 "example.com/isc@v1.0.0: ISC" go "$tmp/allowed" "$tmp/allowed.pkgs"
	expect "0BSD is recognised" 0 "example.com/zerobsd@v1.0.0: 0BSD" go "$tmp/allowed" "$tmp/allowed.pkgs"
	expect "Zlib is recognised" 0 "example.com/zlib@v1.0.0: Zlib" go "$tmp/allowed" "$tmp/allowed.pkgs"
	expect "OFL-1.1 is recognised" 0 "example.com/ofl@v1.0.0: OFL-1.1" go "$tmp/allowed" "$tmp/allowed.pkgs"
	expect "MIT with the Apache-2.0 notice" 0 "example.com/dual@v3.0.0: MIT Apache-2.0" go "$tmp/allowed" "$tmp/allowed.pkgs"
	has_file "licence file copied" go/example.com/mit@v1.0.0/LICENSE
	has_file "LICENSE.md copied" go/example.com/bsd2@v0.0.0-20240101000000-abcdef012345/LICENSE.md
	has_file "COPYING copied" go/example.com/zlib@v1.0.0/COPYING
	has_file "NOTICE copied" go/example.com/apache@v2.1.0/NOTICE
	has_file "uppercase module path escaped" go/github.com/BurntSushi/toml@v1.4.0/LICENSE
	has_file "Go distribution's LICENSE" go/go@go1.99.1/LICENSE
	has_file "Go distribution's PATENTS" go/go@go1.99.1/PATENTS
	if [ -e "$tmp/out/go/example.com/ofl@v1.0.0/OFL-is-not-a-licence-file-name" ]; then
		fail "other files not copied" "OFL-is-not-a-licence-file-name was copied"
	else
		ok "other files not copied"
	fi
fi

bin replaced 'example.com/original v1.0.0' '=> example.com/replacement v1.2.0'
expect "replacement read from its own folder" 0 "example.com/original@v1.0.0: MIT" go "$tmp/replaced" "$tmp/replaced.pkgs"
[ "$last" -ne 0 ] ||
	has_file "replacement stored under the module it replaces" go/example.com/original@v1.0.0/LICENSE
bin local 'example.com/original v1.0.0' '=> ../local'
expect "replacement by a local folder fails" 1 "replaced by the local folder ../local" go "$tmp/local" "$tmp/local.pkgs"

bin gpl 'example.com/mit v1.0.0' 'example.com/gpl v1.0.0'
expect "GPL module fails" 1 "example.com/gpl@v1.0.0 (LICENSE): GPL is not on the allow list; a new licence needs the maintainer's decision" go "$tmp/gpl" "$tmp/gpl.pkgs"
bin lgpl 'example.com/lgpl v1.0.0'
expect "LGPL module fails" 1 "example.com/lgpl@v1.0.0 (COPYING.LESSER): LGPL is not on the allow list" go "$tmp/lgpl" "$tmp/lgpl.pkgs"
bin mpl 'example.com/mpl v1.0.0'
expect "MPL module fails" 1 "example.com/mpl@v1.0.0 (LICENSE): MPL is not on the allow list" go "$tmp/mpl" "$tmp/mpl.pkgs"
bin mitplusgpl 'example.com/mitplusgpl v1.0.0'
expect "MIT file next to a GPL file fails" 1 "example.com/mitplusgpl@v1.0.0 (COPYING): GPL is not on the allow list" go "$tmp/mitplusgpl" "$tmp/mitplusgpl.pkgs"
bin unknown 'example.com/unknown v1.0.0'
expect "unknown licence text fails" 1 "example.com/unknown@v1.0.0 (LICENSE): unknown licence text (matches no text of the allow list)" go "$tmp/unknown" "$tmp/unknown.pkgs"
bin mit0 'example.com/mit0 v1.0.0'
expect "MIT-0 (no notice condition) is unknown" 1 "example.com/mit0@v1.0.0 (LICENSE): unknown licence text" go "$tmp/mit0" "$tmp/mit0.pkgs"
bin nolicence 'example.com/mit v1.0.0' 'example.com/nolicence v1.0.0'
expect "module without licence file fails" 1 "example.com/nolicence@v1.0.0: no licence file" go "$tmp/nolicence" "$tmp/nolicence.pkgs"
bin missing 'example.com/notdownloaded v1.0.0'
expect "module missing from the cache fails" 1 "example.com/notdownloaded@v1.0.0: not in the module cache" go "$tmp/missing" "$tmp/missing.pkgs"
bin nodeps
expect "binary without dependencies is an input error" 2 "lists no dependencies" go "$tmp/nodeps" "$tmp/nodeps.pkgs"
expect "missing binary is an input error" 2 "no such binary" go "$tmp/nonexistent" "$tmp/nonexistent.pkgs"

# Subfolders: the folders of linked packages and those between them and the
# module root, each without its subfolders.
bin nested 'example.com/nested v1.0.0' 'example.com/dirname v1.0.0'
pkgs nested 'example.com/nested example.com/nested/sub/deep' 'example.com/nested example.com/nested/a/b/c' \
	'example.com/dirname example.com/dirname/licenses'
expect "licences in linked subfolders pass" 0 "" go "$tmp/nested" "$tmp/nested.pkgs"
if [ "$last" -eq 0 ]; then
	expect "nested licence classified and named with its folder" 0 "example.com/nested@v1.0.0: BSD-3-Clause; sub: ISC" go "$tmp/nested" "$tmp/nested.pkgs"
	has_file "nested LICENSE copied with its relative path" go/example.com/nested@v1.0.0/sub/LICENSE
	has_file "NOTICE in a folder between a linked package and the root" go/example.com/nested@v1.0.0/a/b/NOTICE
	has_file "package folder named like a licence file" go/example.com/dirname@v1.0.0/licenses/LICENSE.txt
	for f in sub/notice_response.go sub/testdata/LICENSE notlinked/LICENSE notlinked/deeper/LICENSE; do
		if [ -e "$tmp/out/go/example.com/nested@v1.0.0/$f" ]; then
			fail "$f not taken" "it was copied"
		else
			ok "$f not taken"
		fi
	done
	if [ -e "$tmp/out/go/example.com/nested@v1.0.0/sub/deep" ]; then
		fail "no folder for a linked package without licence files" "sub/deep was made"
	else
		ok "no folder for a linked package without licence files"
	fi
fi
bin nestedgpl 'example.com/nestedgpl v1.0.0'
pkgs nestedgpl 'example.com/nestedgpl example.com/nestedgpl/lib'
expect "GPL file in a linked subfolder fails" 1 "example.com/nestedgpl@v1.0.0 (lib/COPYING): GPL is not on the allow list" go "$tmp/nestedgpl" "$tmp/nestedgpl.pkgs"
bin nestedunknown 'example.com/nestedunknown v1.0.0'
pkgs nestedunknown 'example.com/nestedunknown example.com/nestedunknown/lib/x'
expect "unknown text in a folder above a linked package fails" 1 "example.com/nestedunknown@v1.0.0 (lib/LICENSE.txt): unknown licence text" go "$tmp/nestedunknown" "$tmp/nestedunknown.pkgs"
bin nestedgone 'example.com/mit v1.0.0'
pkgs nestedgone 'example.com/mit example.com/mit/gone'
expect "linked package folder missing in the module fails" 1 "example.com/mit@v1.0.0: the folder gone of a linked package is missing" go "$tmp/nestedgone" "$tmp/nestedgone.pkgs"
# The package list must belong to the binary.
bin listextra 'example.com/mit v1.0.0'
pkgs listextra 'example.com/bsd3 example.com/bsd3'
expect "package list with a module not in the binary fails" 1 "lists packages of example.com/bsd3, which is not in" go "$tmp/listextra" "$tmp/listextra.pkgs"
bin listshort 'example.com/mit v1.0.0' 'example.com/bsd3 v1.0.0'
printf '\nexample.com/mit example.com/mit\n' >"$tmp/listshort.pkgs"
expect "package list without a module of the binary fails" 1 "lists no package of example.com/bsd3, which is in" go "$tmp/listshort" "$tmp/listshort.pkgs"
bin listoutside 'example.com/mit v1.0.0'
pkgs listoutside 'example.com/mit example.com/mitx/y'
expect "package outside its module's path fails" 1 "the package example.com/mitx/y is outside its module's path" go "$tmp/listoutside" "$tmp/listoutside.pkgs"
bin listbad 'example.com/mit v1.0.0'
pkgs listbad 'example.com/mit'
expect "package list line without a package fails" 1 "not a \"module package\" line: example.com/mit" go "$tmp/listbad" "$tmp/listbad.pkgs"
expect "missing package list is an input error" 2 "no such package list" go "$tmp/listbad" "$tmp/nonexistent.pkgs"

echo "== npm"
# pkg NAME@VERSION [FILE TEXT]...: a package folder under $tmp/nm.
pkg() {
	d=$tmp/nm/$1
	shift
	mkdir -p "$d"
	printf '{}\n' >"$d/package.json"
	while [ $# -ge 2 ]; do
		printf '%s\n' "$2" >"$d/$1"
		shift 2
	done
}
pkg react@19.0.0 LICENSE "$mit"
pkg @scope/a@1.0.0 LICENSE "$mit" NOTICE 'Scope A notice' THIRD_PARTY_NOTICES.md 'Scope A builds on B (Apache-2.0).'
pkg @scope/a@2.0.0 LICENSE.md "$mit"
pkg dual@1.0.0 LICENSE "$mit"
pkg tslib@2.8.1 LICENSE.txt "$zerobsd"
pkg nolicence@1.0.0 README.md 'No licence here.'
# The project's own scope and look-alikes, all with the design system's
# non-SPDX licence string.
pkg @pklnx/design-system@0.5.0 LICENSE "$mit" THIRD_PARTY_NOTICES.md 'Builds on Carbon (Apache-2.0).' BRAND-ASSETS.md 'The archivum marks: all rights reserved.' brand.svg '<svg/>'
pkg @pklnx/nolicence@1.0.0 README.md 'No licence here.'
pkg design-system@0.5.0 LICENSE "$mit"
pkg @pklnx-evil/x@1.0.0 LICENSE "$mit"
pkg pklnx/x@1.0.0 LICENSE "$mit"
pkg @other/pklnx@1.0.0 LICENSE "$mit"

# entry LICENCE NAME VERSION... : one entry of the pnpm JSON (paths under
# $tmp/nm); json FILE ENTRY...: the whole object, keyed by licence.
entry() {
	lic=$1 name=$2
	shift 2
	vs='' ps=''
	for v in "$@"; do
		vs="$vs${vs:+,}\"$v\""
		ps="$ps${ps:+,}\"$tmp/nm/$name@$v\""
	done
	if [ "$lic" = "-" ]; then
		printf '{"name":"%s","versions":[%s],"paths":[%s]}' "$name" "$vs" "$ps"
	else
		printf '{"name":"%s","versions":[%s],"paths":[%s],"license":"%s"}' "$name" "$vs" "$ps" "$lic"
	fi
}
json() {
	f=$tmp/$1
	shift
	{
		printf '{'
		i=0
		for e in "$@"; do
			[ "$i" -eq 0 ] || printf ','
			printf '"k%s":[%s]' "$i" "$e"
			i=$((i + 1))
		done
		printf '}\n'
	} >"$f"
}

# One package with licence LIC: json case-NAME with dual@1.0.0.
one() {
	json "npm-$1" "$(entry "$2" dual 1.0.0)"
}

json npm-allowed "$(entry MIT react 19.0.0)" "$(entry MIT @scope/a 1.0.0 2.0.0)" "$(entry 0BSD tslib 2.8.1)"
expect "allowed npm licences pass" 0 "react@19.0.0: MIT" npm "$tmp/npm-allowed"
if [ "$last" -eq 0 ]; then
	has_file "npm licence file copied" npm/react@19.0.0/LICENSE
	has_file "scoped package, first version" npm/@scope/a@1.0.0/LICENSE
	has_file "npm NOTICE copied" npm/@scope/a@1.0.0/NOTICE
	has_file "npm THIRD_PARTY_NOTICES copied" npm/@scope/a@1.0.0/THIRD_PARTY_NOTICES.md
	has_file "scoped package, second version" npm/@scope/a@2.0.0/LICENSE.md
	has_file "LICENSE.txt copied" npm/tslib@2.8.1/LICENSE.txt
fi
one or-gpl 'MIT OR GPL-3.0-only'
expect "MIT OR GPL-3.0-only passes" 0 "dual@1.0.0: MIT OR GPL-3.0-only" npm "$tmp/npm-or-gpl"
one paren '(MIT OR Apache-2.0)'
expect "(MIT OR Apache-2.0) passes" 0 "" npm "$tmp/npm-paren"
one and-allowed 'MIT AND ISC'
expect "MIT AND ISC passes" 0 "" npm "$tmp/npm-and-allowed"
one case 'apache-2.0'
expect "licence ids ignore case" 0 "" npm "$tmp/npm-case"
one and-gpl 'MIT AND GPL-3.0-only'
expect "MIT AND GPL-3.0-only fails" 1 "dual@1.0.0: GPL-3.0-only is not on the allow list (licence: MIT AND GPL-3.0-only)" npm "$tmp/npm-and-gpl"
one gpl 'GPL-3.0-only'
expect "GPL-3.0-only fails" 1 "dual@1.0.0: GPL-3.0-only is not on the allow list (licence: GPL-3.0-only); a new licence needs the maintainer's decision" npm "$tmp/npm-gpl"
# AND binds more tightly than OR: (GPL AND MIT) OR ISC is allowed.
one precedence 'GPL-3.0-only AND MIT OR ISC'
expect "AND binds more tightly than OR" 0 "" npm "$tmp/npm-precedence"
one precedence2 'ISC OR MIT AND GPL-3.0-only'
expect "AND binds more tightly than OR, other order" 0 "" npm "$tmp/npm-precedence2"
one paren-and '(ISC OR MIT) AND GPL-3.0-only'
expect "parentheses group before AND" 1 "is not on the allow list" npm "$tmp/npm-paren-and"
one mpl 'MPL-2.0'
expect "MPL-2.0 fails" 1 "MPL-2.0 is not on the allow list" npm "$tmp/npm-mpl"
one with 'Apache-2.0 WITH LLVM-exception'
expect "licence with an exception fails" 1 "Apache-2.0 WITH LLVM-exception is not on the allow list" npm "$tmp/npm-with"
one unknown 'Unknown'
expect "pnpm's Unknown fails as unknown" 1 "dual@1.0.0: unknown licence 'Unknown' (not an SPDX expression)" npm "$tmp/npm-unknown"
one nonspdx 'MIT, brand marks excepted'
expect "non-SPDX licence fails as unknown" 1 "unknown licence 'MIT, brand marks excepted'" npm "$tmp/npm-nonspdx"
one seelicence 'SEE LICENSE IN LICENSE'
expect "SEE LICENSE IN fails as unknown" 1 "unknown licence 'SEE LICENSE IN LICENSE'" npm "$tmp/npm-seelicence"
one missing -
expect "missing licence field fails as unknown" 1 "dual@1.0.0: unknown licence ''" npm "$tmp/npm-missing"
one dangling 'MIT OR'
expect "incomplete expression fails as unknown" 1 "unknown licence 'MIT OR'" npm "$tmp/npm-dangling"
one unclosed '(MIT OR ISC'
expect "unclosed parenthesis fails as unknown" 1 "unknown licence '(MIT OR ISC'" npm "$tmp/npm-unclosed"
# The project's own packages (@pklnx/ scope, coordinator decision on #674):
# recorded with their declared licence, not judged against the allow list,
# licence files copied; outside the exact scope the same string fails.
brand='SEE LICENSE IN LICENSE'
json npm-own "$(entry "$brand" @pklnx/design-system 0.5.0)" "$(entry MIT react 19.0.0)"
expect "own @pklnx/ package passes with a non-SPDX licence" 0 "@pklnx/design-system@0.5.0: own package (@pklnx/ scope), not judged against the allow list; declared licence 'SEE LICENSE IN LICENSE'" npm "$tmp/npm-own"
if [ "$last" -eq 0 ]; then
	has_file "own package's licence file copied" npm/@pklnx/design-system@0.5.0/LICENSE
	has_file "own package's THIRD_PARTY_NOTICES copied" npm/@pklnx/design-system@0.5.0/THIRD_PARTY_NOTICES.md
	has_file "own package's BRAND-ASSETS copied" npm/@pklnx/design-system@0.5.0/BRAND-ASSETS.md
	lacks_file "a brand file itself is not copied" npm/@pklnx/design-system@0.5.0/brand.svg
	has_file "other packages still copied next to it" npm/react@19.0.0/LICENSE
fi
json npm-own-nolicence "$(entry "$brand" @pklnx/nolicence 1.0.0)"
expect "own @pklnx/ package without licence file fails" 1 "@pklnx/nolicence@1.0.0: no licence file" npm "$tmp/npm-own-nolicence"
json npm-unscoped-brand "$(entry "$brand" design-system 0.5.0)"
expect "same licence string outside the scope fails as unknown" 1 "design-system@0.5.0: unknown licence 'SEE LICENSE IN LICENSE' (not an SPDX expression)" npm "$tmp/npm-unscoped-brand"
json npm-lookalike "$(entry "$brand" @pklnx-evil/x 1.0.0)"
expect "look-alike scope @pklnx-evil/ fails as unknown" 1 "@pklnx-evil/x@1.0.0: unknown licence 'SEE LICENSE IN LICENSE'" npm "$tmp/npm-lookalike"
json npm-noat "$(entry "$brand" pklnx/x 1.0.0)"
expect "pklnx/ without @ fails as unknown" 1 "pklnx/x@1.0.0: unknown licence 'SEE LICENSE IN LICENSE'" npm "$tmp/npm-noat"
json npm-otherscope "$(entry "$brand" @other/pklnx 1.0.0)"
expect "pklnx elsewhere in the name fails as unknown" 1 "@other/pklnx@1.0.0: unknown licence 'SEE LICENSE IN LICENSE'" npm "$tmp/npm-otherscope"
json npm-own-and-foreign "$(entry "$brand" @pklnx/design-system 0.5.0)" "$(entry "$brand" design-system 0.5.0)"
expect "own package does not excuse a foreign one next to it" 1 "design-system@0.5.0: unknown licence" npm "$tmp/npm-own-and-foreign"
json npm-nolicence "$(entry MIT nolicence 1.0.0)"
expect "npm package without licence file fails" 1 "nolicence@1.0.0: no licence file" npm "$tmp/npm-nolicence"
json npm-nofolder "$(entry MIT gone 1.0.0)"
expect "npm package folder missing fails" 1 "gone@1.0.0: package folder" npm "$tmp/npm-nofolder"
printf '[]\n' >"$tmp/npm-array"
expect "JSON that is not an object is an input error" 2 "cannot read" npm "$tmp/npm-array"
printf '{"MIT":[{"name":"old","version":"1.0.0","path":"/x","license":"MIT"}]}\n' >"$tmp/npm-oldformat"
expect "entry without versions and paths is an input error" 2 "cannot read" npm "$tmp/npm-oldformat"

echo "== usage"
expect "unknown mode" 2 "unknown mode" cargo "$tmp/allowed"
expect "go mode without package list" 2 "usage:" go "$tmp/allowed"

echo "$passed passed, $failed failed"
[ "$failed" -eq 0 ]
