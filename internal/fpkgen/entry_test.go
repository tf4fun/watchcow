package fpkgen

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// TestParseEntries_DefaultEntry tests parsing of default entry (watchcow.service_port style)
func TestParseEntries_DefaultEntry(t *testing.T) {
	labels := map[string]string{
		"watchcow.enable":       "true",
		"watchcow.service_port": "8080",
		"watchcow.protocol":     "https",
		"watchcow.path":         "/app",
		"watchcow.ui_type":      "iframe",
		"watchcow.all_users":    "false",
		"watchcow.title":        "My App",
		"watchcow.icon":         "https://example.com/icon.png",
	}

	entries := ParseEntries(labels, "Test App", "https://default.icon/icon.png", "9090")

	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}

	e := entries[0]
	if e.Name != "" {
		t.Errorf("expected empty name for default entry, got %q", e.Name)
	}
	if e.Title != "My App" {
		t.Errorf("expected title 'My App', got %q", e.Title)
	}
	if e.Port != "8080" {
		t.Errorf("expected port '8080', got %q", e.Port)
	}
	if e.Protocol != "https" {
		t.Errorf("expected protocol 'https', got %q", e.Protocol)
	}
	if e.Path != "/app" {
		t.Errorf("expected path '/app', got %q", e.Path)
	}
	if e.UIType != "iframe" {
		t.Errorf("expected ui_type 'iframe', got %q", e.UIType)
	}
	if e.AllUsers != false {
		t.Errorf("expected all_users false, got true")
	}
	if e.Icon != "https://example.com/icon.png" {
		t.Errorf("expected custom icon, got %q", e.Icon)
	}
}

// TestParseEntries_DefaultEntryDefaults tests default values for default entry
func TestParseEntries_DefaultEntryDefaults(t *testing.T) {
	labels := map[string]string{
		"watchcow.enable":       "true",
		"watchcow.service_port": "8080",
	}

	entries := ParseEntries(labels, "Test App", "https://default.icon/icon.png", "9090")

	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}

	e := entries[0]
	// Check defaults
	if e.Title != "Test App" {
		t.Errorf("expected title from display_name 'Test App', got %q", e.Title)
	}
	if e.Protocol != "http" {
		t.Errorf("expected default protocol 'http', got %q", e.Protocol)
	}
	if e.Path != "/" {
		t.Errorf("expected default path '/', got %q", e.Path)
	}
	if e.UIType != "url" {
		t.Errorf("expected default ui_type 'url', got %q", e.UIType)
	}
	if e.AllUsers != true {
		t.Errorf("expected default all_users true, got false")
	}
	if e.Icon != "https://default.icon/icon.png" {
		t.Errorf("expected default icon, got %q", e.Icon)
	}
}

// TestParseEntries_NamedEntry tests parsing of named entry (watchcow.admin.service_port style)
func TestParseEntries_NamedEntry(t *testing.T) {
	labels := map[string]string{
		"watchcow.enable":             "true",
		"watchcow.admin.service_port": "8081",
		"watchcow.admin.protocol":     "http",
		"watchcow.admin.path":         "/admin",
		"watchcow.admin.ui_type":      "iframe",
		"watchcow.admin.all_users":    "false",
		"watchcow.admin.title":        "Admin Panel",
		"watchcow.admin.icon":         "https://example.com/admin-icon.png",
	}

	entries := ParseEntries(labels, "Test App", "https://default.icon/icon.png", "9090")

	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}

	e := entries[0]
	if e.Name != "admin" {
		t.Errorf("expected name 'admin', got %q", e.Name)
	}
	if e.Title != "Admin Panel" {
		t.Errorf("expected title 'Admin Panel', got %q", e.Title)
	}
	if e.Port != "8081" {
		t.Errorf("expected port '8081', got %q", e.Port)
	}
	if e.AllUsers != false {
		t.Errorf("expected all_users false, got true")
	}
}

// TestParseEntries_NamedEntryDefaultTitle tests default title for named entry
func TestParseEntries_NamedEntryDefaultTitle(t *testing.T) {
	labels := map[string]string{
		"watchcow.enable":             "true",
		"watchcow.admin.service_port": "8081",
	}

	entries := ParseEntries(labels, "Test App", "https://default.icon/icon.png", "9090")

	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}

	e := entries[0]
	// Named entry should have title "display_name - entry_name"
	expectedTitle := "Test App - admin"
	if e.Title != expectedTitle {
		t.Errorf("expected title %q, got %q", expectedTitle, e.Title)
	}
}

// TestParseEntries_MultipleEntries tests multiple entries (default + named)
func TestParseEntries_MultipleEntries(t *testing.T) {
	labels := map[string]string{
		"watchcow.enable": "true",
		// Default entry
		"watchcow.service_port": "8080",
		"watchcow.title":        "Main App",
		// Admin entry
		"watchcow.admin.service_port": "8081",
		"watchcow.admin.title":        "Admin Panel",
		"watchcow.admin.all_users":    "false",
		// API entry
		"watchcow.api.service_port": "8082",
		"watchcow.api.path":         "/api",
		"watchcow.api.no_display":   "true",
	}

	entries := ParseEntries(labels, "Test App", "https://default.icon/icon.png", "9090")

	if len(entries) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(entries))
	}

	// Find each entry
	var defaultEntry, adminEntry, apiEntry *Entry
	for i := range entries {
		switch entries[i].Name {
		case "":
			defaultEntry = &entries[i]
		case "admin":
			adminEntry = &entries[i]
		case "api":
			apiEntry = &entries[i]
		}
	}

	if defaultEntry == nil {
		t.Error("default entry not found")
	} else {
		if defaultEntry.Title != "Main App" {
			t.Errorf("default entry title: expected 'Main App', got %q", defaultEntry.Title)
		}
		if defaultEntry.Port != "8080" {
			t.Errorf("default entry port: expected '8080', got %q", defaultEntry.Port)
		}
	}

	if adminEntry == nil {
		t.Error("admin entry not found")
	} else {
		if adminEntry.Title != "Admin Panel" {
			t.Errorf("admin entry title: expected 'Admin Panel', got %q", adminEntry.Title)
		}
		if adminEntry.AllUsers != false {
			t.Error("admin entry should have all_users=false")
		}
	}

	if apiEntry == nil {
		t.Error("api entry not found")
	} else {
		if apiEntry.Path != "/api" {
			t.Errorf("api entry path: expected '/api', got %q", apiEntry.Path)
		}
		if apiEntry.NoDisplay != true {
			t.Error("api entry should have no_display=true")
		}
		// Default title for named entry
		if apiEntry.Title != "Test App - api" {
			t.Errorf("api entry title: expected 'Test App - api', got %q", apiEntry.Title)
		}
	}
}

// TestParseEntries_OnlyNamedEntries tests scenario with only named entries (no default)
func TestParseEntries_OnlyNamedEntries(t *testing.T) {
	labels := map[string]string{
		"watchcow.enable": "true",
		// Only named entries, no default
		"watchcow.main.service_port":  "8080",
		"watchcow.main.title":         "Main",
		"watchcow.admin.service_port": "8081",
		"watchcow.admin.title":        "Admin",
	}

	entries := ParseEntries(labels, "Test App", "https://default.icon/icon.png", "9090")

	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}

	// Verify no default entry exists
	for _, e := range entries {
		if e.Name == "" {
			t.Error("should not have a default entry")
		}
	}
}

func TestParseEntriesSortsNamedEntries(t *testing.T) {
	labels := map[string]string{
		"watchcow.zeta.service_port":  "9000",
		"watchcow.alpha.service_port": "3000",
		"watchcow.main.service_port":  "8080",
	}

	entries := ParseEntries(labels, "Test App", "icon.png", "9090")
	got := []string{entries[0].Name, entries[1].Name, entries[2].Name}
	want := []string{"alpha", "main", "zeta"}
	if !slices.Equal(got, want) {
		t.Errorf("entry order = %v, want %v", got, want)
	}
}

// TestParseEntries_FileTypes tests file_types parsing
func TestParseEntries_FileTypes(t *testing.T) {
	labels := map[string]string{
		"watchcow.enable":            "true",
		"watchcow.editor.path":       "/edit",
		"watchcow.editor.file_types": "txt, md, json, xml",
		"watchcow.editor.no_display": "true",
	}

	entries := ParseEntries(labels, "Editor", "https://default.icon/icon.png", "8080")

	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}

	e := entries[0]
	expectedTypes := []string{"txt", "md", "json", "xml"}
	if len(e.FileTypes) != len(expectedTypes) {
		t.Fatalf("expected %d file types, got %d", len(expectedTypes), len(e.FileTypes))
	}
	for i, ft := range expectedTypes {
		if e.FileTypes[i] != ft {
			t.Errorf("file type %d: expected %q, got %q", i, ft, e.FileTypes[i])
		}
	}
}

// TestParseEntries_Control tests control settings parsing
func TestParseEntries_Control(t *testing.T) {
	labels := map[string]string{
		"watchcow.enable":                    "true",
		"watchcow.service_port":              "8080",
		"watchcow.control.access_perm":       "readonly",
		"watchcow.control.port_perm":         "hidden",
		"watchcow.control.path_perm":         "editable",
		"watchcow.admin.service_port":        "8081",
		"watchcow.admin.control.access_perm": "editable",
	}

	entries := ParseEntries(labels, "Test App", "https://default.icon/icon.png", "9090")

	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}

	// Find default entry
	var defaultEntry, adminEntry *Entry
	for i := range entries {
		switch entries[i].Name {
		case "":
			defaultEntry = &entries[i]
		case "admin":
			adminEntry = &entries[i]
		}
	}

	if defaultEntry == nil || defaultEntry.Control == nil {
		t.Fatal("default entry or its control is nil")
	}
	if defaultEntry.Control.AccessPerm != "readonly" {
		t.Errorf("default entry access_perm: expected 'readonly', got %q", defaultEntry.Control.AccessPerm)
	}
	if defaultEntry.Control.PortPerm != "hidden" {
		t.Errorf("default entry port_perm: expected 'hidden', got %q", defaultEntry.Control.PortPerm)
	}
	if defaultEntry.Control.PathPerm != "editable" {
		t.Errorf("default entry path_perm: expected 'editable', got %q", defaultEntry.Control.PathPerm)
	}

	if adminEntry == nil || adminEntry.Control == nil {
		t.Fatal("admin entry or its control is nil")
	}
	if adminEntry.Control.AccessPerm != "editable" {
		t.Errorf("admin entry access_perm: expected 'editable', got %q", adminEntry.Control.AccessPerm)
	}
}

// TestGenerateUIConfigJSON tests JSON generation for UI config
func TestGenerateUIConfigJSON(t *testing.T) {
	config := &AppConfig{
		AppName:     "watchcow.testapp",
		DisplayName: "Test App",
		Entries: []Entry{
			{
				Name:     "",
				Title:    "Test App",
				Protocol: "http",
				Port:     "8080",
				Path:     "/",
				UIType:   "url",
				AllUsers: true,
				Icon:     "https://example.com/icon.png",
			},
			{
				Name:      "admin",
				Title:     "Admin Panel",
				Protocol:  "https",
				Port:      "8081",
				Path:      "/admin",
				UIType:    "iframe",
				AllUsers:  false,
				Icon:      "https://example.com/admin-icon.png",
				FileTypes: []string{"txt", "md"},
				NoDisplay: true,
				Control: &EntryControl{
					AccessPerm: "readonly",
					PortPerm:   "hidden",
				},
			},
		},
	}

	data := NewTemplateData(config)
	jsonBytes, err := GenerateUIConfigJSON(data)
	if err != nil {
		t.Fatalf("GenerateUIConfigJSON failed: %v", err)
	}

	// Parse and verify JSON structure
	var result UIConfig
	if err := json.Unmarshal(jsonBytes, &result); err != nil {
		t.Fatalf("failed to parse generated JSON: %v", err)
	}

	// Check default entry
	defaultEntry, ok := result.URL["watchcow.testapp.main"]
	if !ok {
		t.Error("default entry 'watchcow.testapp.main' not found in JSON")
	} else {
		if defaultEntry.Title != "Test App" {
			t.Errorf("default entry title: expected 'Test App', got %q", defaultEntry.Title)
		}
		if defaultEntry.Port != "8080" {
			t.Errorf("default entry port: expected '8080', got %q", defaultEntry.Port)
		}
		if defaultEntry.AllUsers != true {
			t.Error("default entry should have allUsers=true")
		}
	}

	// Check admin entry
	adminEntry, ok := result.URL["watchcow.testapp.admin"]
	if !ok {
		t.Error("admin entry 'watchcow.testapp.admin' not found in JSON")
	} else {
		if adminEntry.Title != "Admin Panel" {
			t.Errorf("admin entry title: expected 'Admin Panel', got %q", adminEntry.Title)
		}
		if adminEntry.AllUsers != false {
			t.Error("admin entry should have allUsers=false")
		}
		if len(adminEntry.FileTypes) != 2 {
			t.Errorf("admin entry file types: expected 2, got %d", len(adminEntry.FileTypes))
		}
		if !adminEntry.NoDisplay {
			t.Error("admin entry should have noDisplay=true")
		}
		if adminEntry.Control == nil {
			t.Error("admin entry control should not be nil")
		} else {
			if adminEntry.Control.AccessPerm != "readonly" {
				t.Errorf("admin entry control.accessPerm: expected 'readonly', got %q", adminEntry.Control.AccessPerm)
			}
			if adminEntry.Control.PortPerm != "hidden" {
				t.Errorf("admin entry control.portPerm: expected 'hidden', got %q", adminEntry.Control.PortPerm)
			}
		}
	}
}

// TestTemplateData_DefaultLaunchEntry tests DefaultLaunchEntry is set correctly
func TestTemplateData_DefaultLaunchEntry(t *testing.T) {
	// Test with default entry (displayable)
	config1 := &AppConfig{
		AppName: "watchcow.app1",
		Entries: []Entry{
			{Name: "", Title: "Main", Port: "8080"},
			{Name: "admin", Title: "Admin", Port: "8081"},
		},
	}
	data1 := NewTemplateData(config1)
	if data1.DefaultLaunchEntry != "watchcow.app1.main" {
		t.Errorf("with default entry, DefaultLaunchEntry should be 'watchcow.app1.main', got %q", data1.DefaultLaunchEntry)
	}
	if data1.Port != "8080" {
		t.Errorf("manifest port should match unnamed launch entry, got %q", data1.Port)
	}

	// The unnamed compatibility entry remains the launch target even if it is not first.
	config1b := &AppConfig{
		AppName: "watchcow.app1b",
		Entries: []Entry{
			{Name: "admin", Title: "Admin", Port: "8081"},
			{Name: "", Title: "Main", Port: "8080"},
		},
	}
	if got := NewTemplateData(config1b).DefaultLaunchEntry; got != "watchcow.app1b.main" {
		t.Errorf("unnamed entry should be preferred, got %q", got)
	}

	// Test with only named entries (no default)
	config2 := &AppConfig{
		AppName: "watchcow.app2",
		Entries: []Entry{
			{Name: "main", Title: "Main", Port: "8080"},
			{Name: "admin", Title: "Admin", Port: "8081"},
		},
	}
	data2 := NewTemplateData(config2)
	// Should use first displayable entry's full name
	if data2.DefaultLaunchEntry != "watchcow.app2.main" {
		t.Errorf("with only named entries, DefaultLaunchEntry should be 'watchcow.app2.main', got %q", data2.DefaultLaunchEntry)
	}
	if data2.Port != "8080" {
		t.Errorf("manifest port should match named launch entry, got %q", data2.Port)
	}

	// Test with first entry having NoDisplay=true
	config3 := &AppConfig{
		AppName: "watchcow.app3",
		Entries: []Entry{
			{Name: "api", Title: "API", Port: "8080", NoDisplay: true},
			{Name: "web", Title: "Web", Port: "8081", NoDisplay: false},
		},
	}
	data3 := NewTemplateData(config3)
	// Should skip first entry (NoDisplay=true) and use second entry
	if data3.DefaultLaunchEntry != "watchcow.app3.web" {
		t.Errorf("should skip NoDisplay entry, DefaultLaunchEntry should be 'watchcow.app3.web', got %q", data3.DefaultLaunchEntry)
	}

	// Test with all entries having NoDisplay=true
	config4 := &AppConfig{
		AppName: "watchcow.app4",
		Entries: []Entry{
			{Name: "api", Title: "API", Port: "8080", NoDisplay: true},
			{Name: "hook", Title: "Hook", Port: "8081", NoDisplay: true},
		},
	}
	data4 := NewTemplateData(config4)
	// Should be empty when no displayable entries
	if data4.DefaultLaunchEntry != "" {
		t.Errorf("with all NoDisplay=true, DefaultLaunchEntry should be empty, got %q", data4.DefaultLaunchEntry)
	}

	config5 := &AppConfig{
		AppName: "watchcow.app5",
		Port:    "8080",
		Entries: []Entry{{Name: "", Port: "8080", Redirect: "https://example.com"}},
	}
	data5 := NewTemplateData(config5)
	if data5.Port != "" {
		t.Errorf("CGI redirect entry should omit manifest service_port, got %q", data5.Port)
	}
}

func TestUnnamedEntryAvoidsNamedDesktopIDs(t *testing.T) {
	data := NewTemplateData(&AppConfig{
		AppName: "watchcow.app",
		Entries: []Entry{
			{Name: "main2", Port: "8082"},
			{Port: "8080"},
			{Name: "main", Port: "8081"},
		},
	})
	if data.DefaultLaunchEntry != "watchcow.app.main3" {
		t.Fatalf("default launch entry = %q", data.DefaultLaunchEntry)
	}
	raw, err := GenerateUIConfigJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	var config UIConfig
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	for id, port := range map[string]string{
		"watchcow.app.main": "8081", "watchcow.app.main2": "8082", "watchcow.app.main3": "8080",
	} {
		if entry := config.URL[id]; entry == nil || entry.Port != port {
			t.Errorf("desktop entry %s = %+v, want port %s", id, entry, port)
		}
	}
}

func TestManifestServicePortFollowsLaunchEntry(t *testing.T) {
	engine, err := NewTemplateEngine()
	if err != nil {
		t.Fatalf("NewTemplateEngine() error = %v", err)
	}

	normal := NewTemplateData(&AppConfig{
		AppName: "watchcow.normal",
		Port:    "9999",
		Entries: []Entry{{Name: "", Port: "8080"}},
	})
	manifest, err := engine.Render("manifest.tmpl", normal)
	if err != nil {
		t.Fatalf("render normal manifest: %v", err)
	}
	if !strings.Contains(string(manifest), "desktop_applaunchname=watchcow.normal.main\nservice_port=8080\n") {
		t.Errorf("normal manifest does not align launch entry and service port:\n%s", manifest)
	}

	redirect := NewTemplateData(&AppConfig{
		AppName: "watchcow.redirect",
		Port:    "8080",
		Entries: []Entry{{Name: "", Port: "8080", Redirect: "https://example.com"}},
	})
	manifest, err = engine.Render("manifest.tmpl", redirect)
	if err != nil {
		t.Fatalf("render redirect manifest: %v", err)
	}
	if strings.Contains(string(manifest), "service_port=") {
		t.Errorf("CGI redirect manifest should omit service_port:\n%s", manifest)
	}
}

// TestHasDefaultEntry tests hasDefaultEntry function
func TestHasDefaultEntry(t *testing.T) {
	tests := []struct {
		name     string
		labels   map[string]string
		expected bool
	}{
		{
			name:     "empty labels",
			labels:   map[string]string{},
			expected: false,
		},
		{
			name: "only named entry",
			labels: map[string]string{
				"watchcow.admin.service_port": "8080",
			},
			expected: false,
		},
		{
			name: "has service_port",
			labels: map[string]string{
				"watchcow.service_port": "8080",
			},
			expected: true,
		},
		{
			name: "has protocol",
			labels: map[string]string{
				"watchcow.protocol": "https",
			},
			expected: true,
		},
		{
			name: "has path",
			labels: map[string]string{
				"watchcow.path": "/app",
			},
			expected: true,
		},
		{
			name: "has title",
			labels: map[string]string{
				"watchcow.title": "My App",
			},
			expected: true,
		},
		{
			name: "has ui_type",
			labels: map[string]string{
				"watchcow.ui_type": "iframe",
			},
			expected: true,
		},
		{
			name: "has redirect",
			labels: map[string]string{
				"watchcow.redirect": "https://example.com",
			},
			expected: true,
		},
		{
			name: "has redirect force external",
			labels: map[string]string{
				"watchcow.redirect_force_external": "true",
			},
			expected: true,
		},
		{
			name: "empty root fields are not configured",
			labels: map[string]string{
				"watchcow.redirect": "",
				"watchcow.icon":     "",
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := hasDefaultEntry(tt.labels)
			if result != tt.expected {
				t.Errorf("hasDefaultEntry() = %v, expected %v", result, tt.expected)
			}
		})
	}
}

func TestHasDefaultEntryRecognizesEveryEntryField(t *testing.T) {
	for field := range entryFields {
		t.Run(field, func(t *testing.T) {
			labels := map[string]string{"watchcow." + field: "configured"}
			if !hasDefaultEntry(labels) {
				t.Errorf("default entry field %q was not recognized", field)
			}
		})
	}
}

func TestParseEntriesCreatesLegacyDefaultWithoutEntryLabels(t *testing.T) {
	entries := ParseEntries(map[string]string{"watchcow.enable": "true"}, "Test App", "icon.png", "9090")

	if len(entries) != 1 {
		t.Fatalf("expected 1 default entry, got %d", len(entries))
	}
	entry := entries[0]
	if entry.Name != "" || entry.Port != "9090" || entry.Title != "Test App" {
		t.Errorf("unexpected default entry: %+v", entry)
	}
}

func TestParseEntriesPreservesStandaloneDefaultFields(t *testing.T) {
	labels := map[string]string{
		"watchcow.file_types":          "txt,md",
		"watchcow.control.access_perm": "readonly",
	}

	entries := ParseEntries(labels, "Test App", "icon.png", "9090")
	if len(entries) != 1 {
		t.Fatalf("expected 1 default entry, got %d", len(entries))
	}
	entry := entries[0]
	if len(entry.FileTypes) != 2 || entry.FileTypes[0] != "txt" || entry.FileTypes[1] != "md" {
		t.Errorf("file types were not preserved: %v", entry.FileTypes)
	}
	if entry.Control == nil || entry.Control.AccessPerm != "readonly" {
		t.Errorf("control was not preserved: %+v", entry.Control)
	}
}

func TestParseEntriesDoesNotCreateDefaultFromEmptyRootLabel(t *testing.T) {
	labels := map[string]string{
		"watchcow.redirect":      "",
		"watchcow.main.redirect": "https://example.com",
	}

	entries := ParseEntries(labels, "Test App", "icon.png", "9090")
	if len(entries) != 1 || entries[0].Name != "main" {
		t.Fatalf("empty root label created an unintended default entry: %+v", entries)
	}
}

func TestParseEntriesIgnoresUnknownControlField(t *testing.T) {
	labels := map[string]string{
		"watchcow.main.redirect":            "https://example.com",
		"watchcow.admin.control.acess_perm": "readonly",
	}

	entries := ParseEntries(labels, "Test App", "icon.png", "9090")
	if len(entries) != 1 || entries[0].Name != "main" {
		t.Fatalf("unknown control field created an entry: %+v", entries)
	}
}

// TestParseEntries_Redirect tests redirect label parsing
func TestParseEntries_Redirect(t *testing.T) {
	labels := map[string]string{
		"watchcow.enable":   "true",
		"watchcow.redirect": "example.com:8080",
	}

	entries := ParseEntries(labels, "Test App", "https://default.icon/icon.png", "9090")

	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}

	e := entries[0]
	if e.Redirect != "example.com:8080" {
		t.Errorf("expected redirect 'example.com:8080', got %q", e.Redirect)
	}
	if e.Name != "" {
		t.Errorf("expected default entry, got name %q", e.Name)
	}
	if e.Port != "9090" {
		t.Errorf("expected fallback port '9090', got %q", e.Port)
	}
}

// TestParseEntries_NamedEntryRedirect tests redirect label parsing for named entries
func TestParseEntries_NamedEntryRedirect(t *testing.T) {
	labels := map[string]string{
		"watchcow.enable":         "true",
		"watchcow.admin.redirect": "admin.example.com",
		// Note: no service_port specified, should inherit defaultPort
	}

	entries := ParseEntries(labels, "Test App", "https://default.icon/icon.png", "9090")

	var adminEntry *Entry
	for i := range entries {
		if entries[i].Name == "admin" {
			adminEntry = &entries[i]
			break
		}
	}

	if adminEntry == nil {
		t.Fatal("admin entry not found")
	}
	if adminEntry.Redirect != "admin.example.com" {
		t.Errorf("expected redirect 'admin.example.com', got %q", adminEntry.Redirect)
	}
	// Named entry without service_port should inherit defaultPort
	if adminEntry.Port != "9090" {
		t.Errorf("expected port '9090' (inherited from defaultPort), got %q", adminEntry.Port)
	}
}

func TestParseEntries_IgnoresInvalidEntryNames(t *testing.T) {
	labels := map[string]string{
		"watchcow.enable":                    "true",
		"watchcow.../evil.service_port":      "8081",
		"watchcow.admin/panel.service_port":  "8082",
		"watchcow.enable.service_port":       "8083",
		"watchcow.valid_entry.service_port":  "8084",
		"watchcow.valid-entry.service_port":  "8085",
		"watchcow.validEntry.redirect":       "example.com",
		"watchcow.validEntry.service_port":   "8086",
		"watchcow.display_name.service_port": "8087",
	}

	entries := ParseEntries(labels, "Test App", "https://default.icon/icon.png", "9090")

	names := make(map[string]bool)
	for _, entry := range entries {
		names[entry.Name] = true
	}

	for _, invalid := range []string{"../evil", "admin/panel", "enable", "display_name"} {
		if names[invalid] {
			t.Errorf("invalid entry %q should have been ignored", invalid)
		}
	}
	for _, valid := range []string{"valid_entry", "valid-entry", "validEntry"} {
		if !names[valid] {
			t.Errorf("valid entry %q should be present", valid)
		}
	}
}

func TestIsValidEntryName(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{name: "lower", in: "admin", want: true},
		{name: "upper", in: "Admin01", want: true},
		{name: "dash", in: "admin-panel", want: true},
		{name: "underscore", in: "admin_panel", want: true},
		{name: "redirect default sentinel", in: "_", want: false},
		{name: "slash", in: "admin/panel", want: false},
		{name: "dot", in: "admin.panel", want: false},
		{name: "parent path", in: "../admin", want: false},
		{name: "reserved", in: "enable", want: false},
		{name: "empty", in: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isValidEntryName(tt.in); got != tt.want {
				t.Errorf("isValidEntryName(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestEntryFieldRootsAreReservedEntryNames(t *testing.T) {
	for field := range entryFields {
		root := strings.SplitN(field, ".", 2)[0]
		t.Run(root, func(t *testing.T) {
			if isValidEntryName(root) {
				t.Errorf("entry field root %q should be reserved", root)
			}
		})
	}
}

// TestGenerateUIConfigJSON_Redirect tests JSON generation with redirect mode
func TestGenerateUIConfigJSON_Redirect(t *testing.T) {
	config := &AppConfig{
		AppName:     "watchcow.testapp",
		DisplayName: "Test App",
		Entries: []Entry{
			{
				Name:     "",
				Title:    "Test App",
				Protocol: "http",
				Port:     "8080",
				Path:     "/dashboard",
				UIType:   "url",
				AllUsers: true,
				Icon:     "https://example.com/icon.png",
				Redirect: "https://external.example.com",
			},
		},
	}

	data := NewTemplateData(config)
	jsonBytes, err := GenerateUIConfigJSON(data)
	if err != nil {
		t.Fatalf("GenerateUIConfigJSON failed: %v", err)
	}

	var result UIConfig
	if err := json.Unmarshal(jsonBytes, &result); err != nil {
		t.Fatalf("failed to parse generated JSON: %v", err)
	}

	entry, ok := result.URL["watchcow.testapp.main"]
	if !ok {
		t.Fatal("entry 'watchcow.testapp.main' not found in JSON")
	}

	// Port should not be present in redirect mode (omitempty)
	if entry.Port != "" {
		t.Errorf("expected empty port in redirect mode, got %q", entry.Port)
	}

	// Verify port key is not in the raw JSON
	if strings.Contains(string(jsonBytes), `"port"`) {
		t.Errorf("port field should not be present in JSON when redirect mode is enabled")
	}

	// URL should be CGI path with appname and entry
	// Format: /cgi/ThirdParty/<appname>/index.cgi/redirect/<appname>/<entry>[/<path>]
	expectedURL := "/cgi/ThirdParty/watchcow.testapp/index.cgi/redirect/watchcow.testapp/_/dashboard"
	if entry.URL != expectedURL {
		t.Errorf("URL should be %q, got %q", expectedURL, entry.URL)
	}
}

// TestGenerateUIConfigJSON_RedirectWithRootPath tests redirect mode with root path
func TestGenerateUIConfigJSON_RedirectWithRootPath(t *testing.T) {
	config := &AppConfig{
		AppName: "watchcow.app",
		Entries: []Entry{
			{
				Name:     "",
				Port:     "3000",
				Path:     "/",
				Redirect: "https://myapp.example.com:8443",
			},
		},
	}

	data := NewTemplateData(config)
	jsonBytes, err := GenerateUIConfigJSON(data)
	if err != nil {
		t.Fatalf("GenerateUIConfigJSON failed: %v", err)
	}

	var result UIConfig
	if err := json.Unmarshal(jsonBytes, &result); err != nil {
		t.Fatalf("failed to parse generated JSON: %v", err)
	}

	entry := result.URL["watchcow.app.main"]

	// URL should be CGI path with appname and entry (no trailing path for root)
	// Format: /cgi/ThirdParty/<appname>/index.cgi/redirect/<appname>/<entry>
	expectedURL := "/cgi/ThirdParty/watchcow.app/index.cgi/redirect/watchcow.app/_"
	if entry.URL != expectedURL {
		t.Errorf("URL should be %q, got %q", expectedURL, entry.URL)
	}
}

func TestGenerateUIConfigJSON_NormalizesRedirectPath(t *testing.T) {
	data := NewTemplateData(&AppConfig{
		AppName: "watchcow.app",
		Entries: []Entry{{
			Path:     "dashboard",
			Redirect: "https://example.com",
		}},
	})
	jsonBytes, err := GenerateUIConfigJSON(data)
	if err != nil {
		t.Fatalf("GenerateUIConfigJSON() error = %v", err)
	}
	var config UIConfig
	if err := json.Unmarshal(jsonBytes, &config); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if got := config.URL["watchcow.app.main"].URL; got != "/cgi/ThirdParty/watchcow.app/index.cgi/redirect/watchcow.app/_/dashboard" {
		t.Errorf("normalized redirect URL = %q", got)
	}
}

// TestIsEntryField tests isEntryField function
func TestIsEntryField(t *testing.T) {
	validFields := []string{
		"service_port", "protocol", "path", "ui_type",
		"all_users", "icon", "title", "file_types", "no_display",
		"control.access_perm", "control.port_perm", "control.path_perm",
		"redirect",
	}

	for _, field := range validFields {
		if !isEntryField(field) {
			t.Errorf("isEntryField(%q) should return true", field)
		}
	}

	invalidFields := []string{
		"enable", "appname", "display_name", "desc", "version", "maintainer",
		"invalid", "random",
	}

	for _, field := range invalidFields {
		if isEntryField(field) {
			t.Errorf("isEntryField(%q) should return false", field)
		}
	}
}
