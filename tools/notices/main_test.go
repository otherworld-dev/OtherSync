package main

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestIsPermissive(t *testing.T) {
	for text, want := range map[string]bool{
		"Permission is hereby granted, free of charge, to any person":                             true,
		"Redistribution and use in source and\nbinary forms, with or without":                     true,
		"Permission to use, copy, modify, and/or distribute this software":                        true,
		"Apache License\n   Version 2.0, January 2004":                                            true,
		"GNU GENERAL PUBLIC LICENSE\nVersion 3":                                                   false,
		"GNU Lesser General Public License":                                                       false,
		"Mozilla Public License Version 2.0":                                                      false,
		"Redistribution and use in source and binary forms ... or the GNU General Public License": false,
		"All rights reserved.":                                                                    false,
	} {
		if got := isPermissive(text); got != want {
			t.Errorf("isPermissive(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestLicenceComments(t *testing.T) {
	const script = "// Copyright A\n//\n// Permission is hereby granted, free of charge\nvar a;\n// just a comment\n" +
		"/*\n BSD 2-Clause License\n\n Redistribution and use in source and binary forms\n*/\nvar b;\n"
	got := licenceComments(script)
	want := []string{
		"Copyright A\n\nPermission is hereby granted, free of charge",
		"BSD 2-Clause License\n\nRedistribution and use in source and binary forms",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestUnknownGroups(t *testing.T) {
	const gradle = `
    implementation("androidx.core:core-ktx:1.13.1")
    implementation(platform("androidx.compose:compose-bom:2024.10.01"))
    implementation("io.coil-kt:coil-compose:2.7.0")
    "playImplementation"("com.example.pay:billing:8.0.0")
    implementation("org.example.new:thing:1.0")
    testImplementation("junit:junit:4.13.2")
`
	got := unknownGroups(gradle, "Coil (io.coil-kt), Copyright")
	want := []string{"com.example.pay", "org.example.new"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

var testOnly = []string{"golang.org/x/net"}

// Every library go.mod lists as a direct dependency has to be somewhere in the
// committed notices, apart from what only tests use.
func TestNoticesCoverDirectDependencies(t *testing.T) {
	mod, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	var notices strings.Builder
	for _, f := range []string{desktopOut, androidOut} {
		b, err := os.ReadFile("../../" + f)
		if err != nil {
			t.Fatal(err)
		}
		notices.Write(b)
	}
	for line := range strings.Lines(string(mod)) {
		f := strings.Fields(line)
		if len(f) != 2 || !strings.HasPrefix(f[1], "v") || !strings.Contains(f[0], ".") || slices.Contains(testOnly, f[0]) {
			continue
		}
		if !strings.Contains(notices.String(), "\n  "+f[0]+" "+f[1]+"\n") {
			t.Errorf("%s %s has no notice: run go run ./tools/notices", f[0], f[1])
		}
	}
}
