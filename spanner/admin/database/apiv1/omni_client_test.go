/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package database

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"strings"
	"testing"

	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestOmniClientAPIIsNotDefinedInGeneratedClient(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "database_admin_client.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("parser.ParseFile(database_admin_client.go): %v", err)
	}
	for _, imp := range file.Imports {
		if imp.Path.Value == `"cloud.google.com/go/spanner/omni"` {
			t.Fatal("database_admin_client.go is generated and must not import handwritten Spanner Omni helpers")
		}
	}

	file, err = parser.ParseFile(fset, "database_admin_client.go", nil, 0)
	if err != nil {
		t.Fatalf("parser.ParseFile(database_admin_client.go): %v", err)
	}
	for _, decl := range file.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			if decl.Name.Name == "NewDatabaseAdminClientWithConfig" {
				t.Fatal("NewDatabaseAdminClientWithConfig must live in a handwritten file, not generated database_admin_client.go")
			}
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				typeSpec, ok := spec.(*ast.TypeSpec)
				if ok && (typeSpec.Name.Name == "ClientConfig" || typeSpec.Name.Name == "OmniClientConfig") {
					t.Fatal("OmniClientConfig/ClientConfig must live in a handwritten file, not generated database_admin_client.go")
				}
			}
		}
	}
}

func TestNewDatabaseAdminClientWithConfigRejectsNilConfig(t *testing.T) {
	_, err := NewDatabaseAdminClientWithConfig(context.Background(), nil)
	if err == nil {
		t.Fatal("NewDatabaseAdminClientWithConfig() err = nil, want error")
	}
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("status.Code(err) = %v, want %v", status.Code(err), codes.InvalidArgument)
	}
}

type testOmniClientConfig struct {
	instanceType          string
	usePlainText          bool
	caCertificateFile     string
	clientCertificateFile string
	clientKeyFile         string
	username              string
	password              []byte
}

func (c testOmniClientConfig) GetInstanceType() string          { return c.instanceType }
func (c testOmniClientConfig) GetUsePlainText() bool            { return c.usePlainText }
func (c testOmniClientConfig) GetCaCertificateFile() string     { return c.caCertificateFile }
func (c testOmniClientConfig) GetClientCertificateFile() string { return c.clientCertificateFile }
func (c testOmniClientConfig) GetClientKeyFile() string         { return c.clientKeyFile }
func (c testOmniClientConfig) GetUsername() string              { return c.username }
func (c testOmniClientConfig) GetPassword() []byte              { return c.password }

func TestNewDatabaseAdminClientWithConfigValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		config      testOmniClientConfig
		wantErrPart string
	}{
		{
			name: "non-OMNI with UsePlainText",
			config: testOmniClientConfig{
				instanceType: "CLOUD",
				usePlainText: true,
			},
			wantErrPart: "can only be set when Type is OMNI",
		},
		{
			name: "non-OMNI with username",
			config: testOmniClientConfig{
				instanceType: "CLOUD",
				username:     "admin",
			},
			wantErrPart: "can only be set when Type is OMNI",
		},
		{
			name: "non-OMNI with password",
			config: testOmniClientConfig{
				password: []byte("secret"),
			},
			wantErrPart: "can only be set when Type is OMNI",
		},
		{
			name: "OMNI plaintext with username and password",
			config: testOmniClientConfig{
				instanceType: omniInstanceType,
				usePlainText: true,
				username:     "admin",
				password:     []byte("secret"),
			},
			wantErrPart: "cannot use plain text with Username and Password authentication",
		},
		{
			name: "OMNI plaintext with username only",
			config: testOmniClientConfig{
				instanceType: omniInstanceType,
				usePlainText: true,
				username:     "admin",
			},
			wantErrPart: "cannot use plain text with Username and Password authentication",
		},
		{
			name: "OMNI plaintext with password only",
			config: testOmniClientConfig{
				instanceType: omniInstanceType,
				usePlainText: true,
				password:     []byte("secret"),
			},
			wantErrPart: "cannot use plain text with Username and Password authentication",
		},
		{
			name: "OMNI TLS with username only",
			config: testOmniClientConfig{
				instanceType: omniInstanceType,
				username:     "admin",
			},
			wantErrPart: "both Username and Password must be specified for Omni authentication",
		},
		{
			name: "OMNI TLS with password only",
			config: testOmniClientConfig{
				instanceType: omniInstanceType,
				password:     []byte("secret"),
			},
			wantErrPart: "both Username and Password must be specified for Omni authentication",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client, err := NewDatabaseAdminClientWithConfig(context.Background(), tt.config)
			if err == nil {
				_ = client.Close()
				t.Fatalf("NewDatabaseAdminClientWithConfig() expected error, got nil")
			}
			if w, g := codes.InvalidArgument, status.Code(err); w != g {
				t.Errorf("NewDatabaseAdminClientWithConfig() status code mismatch (err: %v):\n Want: %v\n  Got: %v", err, w, g)
			}
			if !strings.Contains(err.Error(), tt.wantErrPart) {
				t.Errorf("NewDatabaseAdminClientWithConfig() error message mismatch:\n Want: containing %q\n  Got: %v", tt.wantErrPart, err)
			}
		})
	}
}

func TestNewDatabaseAdminClientWithConfigValidatesTLSAuth(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		config testOmniClientConfig
	}{
		{
			name: "OMNI TLS with username and password",
			config: testOmniClientConfig{
				instanceType: omniInstanceType,
				username:     "admin",
				password:     []byte("secret"),
			},
		},
		{
			name: "OMNI plaintext with empty password slice and no username",
			config: testOmniClientConfig{
				instanceType: omniInstanceType,
				usePlainText: true,
				password:     []byte{},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)

			client, err := NewDatabaseAdminClientWithConfig(
				ctx,
				tt.config,
				option.WithEndpoint("passthrough:///omni-unit-test"),
				option.WithGRPCDialOption(grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
					return nil, errors.New("unit test: network disabled")
				})),
			)
			if err != nil {
				t.Fatalf("NewDatabaseAdminClientWithConfig() unexpected error: %v", err)
			}
			if err := client.Close(); err != nil {
				t.Fatalf("client.Close() unexpected error: %v", err)
			}
		})
	}
}
