/*
Copyright 2019 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package spansql

import (
	"reflect"
	"testing"
	"time"

	"cloud.google.com/go/civil"
)

func boolAddr(b bool) *bool {
	return &b
}

func stringAddr(s string) *string {
	return &s
}

func intAddr(i int) *int {
	return &i
}

func testCreateQueue() *CreateQueue {
	cascade := CascadeOnDelete
	return &CreateQueue{
		Name:        "UserTasks",
		IfNotExists: true,
		Columns: []QueueColumnDef{
			{Name: "UserId", Type: Type{Base: Int64}, NotNull: true, Position: Position{Line: 2}},
			{
				Name: "ShardId", Type: Type{Base: Int64}, Hidden: true, Position: Position{Line: 3},
				Generated: Func{Name: "ABS", Args: []Expr{ID("UserId")}},
			},
			{
				Name: "CreatedAt", Type: Type{Base: Timestamp}, Hidden: true, Position: Position{Line: 4},
				Options: ColumnOptions{AllowCommitTimestamp: boolAddr(true)},
			},
			{
				Name: "UpdatedAt", Type: Type{Base: Timestamp}, Position: Position{Line: 5},
				Options: ColumnOptions{AllowCommitTimestamp: boolAddr(false)},
			},
			{Name: "Payload", Type: Type{Base: JSON}, NotNull: true, Hidden: true, Position: Position{Line: 6}},
		},
		PrimaryKey:        []KeyPart{{Column: "UserId"}, {Column: "ShardId", Desc: true}, {Column: "CreatedAt"}, {Column: "UpdatedAt"}},
		Interleave:        &QueueInterleave{Table: "Users", InParent: true, OnDelete: &cascade},
		RowDeletionPolicy: &RowDeletionPolicy{Column: "CreatedAt", NumDays: 30},
		Options: QueueOptions{
			ReceiveMode: stringAddr("pull"), DisableSend: boolAddr(false), DisableDelivery: boolAddr(true), LocalityGroup: stringAddr("QueueStorage"),
		},
		Position: Position{Line: 1},
	}
}

func TestCreateQueueInterleave(t *testing.T) {
	const prefix = "CREATE QUEUE UserTasks (UserId INT64 NOT NULL, payload BYTES(MAX) NOT NULL) PRIMARY KEY (UserId)"
	noAction := NoActionOnDelete
	for _, tc := range []struct {
		clause string
		want   *QueueInterleave
	}{
		{"", nil},
		{", INTERLEAVE IN Users", &QueueInterleave{Table: "Users"}},
		{", INTERLEAVE IN `Parent`", &QueueInterleave{Table: "Parent"}},
		{", INTERLEAVE IN PARENT Users ON DELETE NO ACTION", &QueueInterleave{Table: "Users", InParent: true, OnDelete: &noAction}},
	} {
		t.Run(tc.clause, func(t *testing.T) {
			stmt, err := ParseDDLStmt(prefix + tc.clause)
			if err != nil {
				t.Fatal(err)
			}
			sql := stmt.SQL()
			reparsed, err := ParseDDLStmt(sql)
			if err != nil {
				t.Fatalf("ParseDDLStmt(%q): %v", sql, err)
			}
			for _, result := range []DDLStmt{stmt, reparsed} {
				got, ok := result.(*CreateQueue)
				if !ok || !reflect.DeepEqual(got.Interleave, tc.want) {
					t.Errorf("got statement %#v, want interleave %#v", result, tc.want)
				}
			}
		})
	}
}

func TestSQL(t *testing.T) {
	reparseDDL := func(s string) (interface{}, error) {
		ddl, err := ParseDDLStmt(s)
		if err != nil {
			return nil, err
		}
		ddl.clearOffset()
		return ddl, nil
	}
	reparseDML := func(s string) (interface{}, error) {
		dml, err := ParseDMLStmt(s)
		if err != nil {
			return nil, err
		}
		return dml, nil
	}
	reparseQuery := func(s string) (interface{}, error) {
		q, err := ParseQuery(s)
		return q, err
	}
	reparseExpr := func(s string) (interface{}, error) {
		e, pe := newParser("f-expr", s).parseExpr()
		if pe != nil {
			return nil, pe
		}
		return e, nil
	}

	latz, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatalf("Loading Los Angeles time zone info: %v", err)
	}

	line := func(n int) Position { return Position{Line: n} }
	tests := []struct {
		data    interface{ SQL() string }
		sql     string
		reparse func(string) (interface{}, error)
	}{
		{
			testCreateQueue(),
			`CREATE QUEUE IF NOT EXISTS UserTasks (
  UserId INT64 NOT NULL,
  ShardId INT64 AS (ABS(UserId)) STORED HIDDEN,
  CreatedAt TIMESTAMP HIDDEN OPTIONS (allow_commit_timestamp = true),
  UpdatedAt TIMESTAMP OPTIONS (allow_commit_timestamp = null),
  Payload JSON NOT NULL HIDDEN
) PRIMARY KEY(UserId, ShardId DESC, CreatedAt, UpdatedAt),
  INTERLEAVE IN PARENT Users ON DELETE CASCADE,
  ROW DELETION POLICY ( OLDER_THAN ( CreatedAt, INTERVAL 30 DAY )),
  OPTIONS (receive_mode = "pull", disable_send = false, disable_delivery = true, locality_group = "QueueStorage")`,
			reparseDDL,
		},
		{
			&CreateTable{
				Name: "Ta",
				Columns: []ColumnDef{
					{Name: "Ca", Type: Type{Base: Bool}, NotNull: true, Position: line(2)},
					{Name: "Cb", Type: Type{Base: Int64}, Position: line(3)},
					{Name: "Cc", Type: Type{Base: Float64}, Position: line(4)},
					{Name: "Cd", Type: Type{Base: String, Len: 17}, Position: line(5)},
					{Name: "Ce", Type: Type{Base: String, Len: MaxLen}, Position: line(6)},
					{Name: "Cf", Type: Type{Base: Bytes, Len: 4711}, Position: line(7)},
					{Name: "Cg", Type: Type{Base: Bytes, Len: MaxLen}, Position: line(8)},
					{Name: "Ch", Type: Type{Base: Date}, Position: line(9)},
					{Name: "Ci", Type: Type{Base: Timestamp}, Options: ColumnOptions{AllowCommitTimestamp: boolAddr(true)}, Position: line(10)},
					{Name: "Cj", Type: Type{Array: true, Base: Int64}, Position: line(11)},
					{Name: "Ck", Type: Type{Array: true, Base: String, Len: MaxLen}, Position: line(12)},
					{Name: "Cl", Type: Type{Base: Timestamp}, Options: ColumnOptions{AllowCommitTimestamp: boolAddr(false)}, Position: line(13)},
					{Name: "Cm", Type: Type{Base: Int64}, Generated: Func{Name: "CHAR_LENGTH", Args: []Expr{ID("Ce")}}, Position: line(14)},
					{Name: "Cn", Type: Type{Base: JSON}, Position: line(15)},
					{Name: "Co", Type: Type{Base: Int64}, Default: IntegerLiteral(1), Position: line(16)},
					{Name: "Cp", Type: Type{Base: Proto, ProtoRef: "a.b.c"}, Position: line(17)},
					{Name: "Cq", Type: Type{Base: UUID}, Position: line(18)},
					{Name: "Cr", Type: Type{Array: true, Base: Proto, ProtoRef: "a.b.c"}, Position: line(19)},
				},
				PrimaryKey: []KeyPart{
					{Column: "Ca"},
					{Column: "Cb", Desc: true},
				},
				Position: line(1),
			},
			`CREATE TABLE Ta (
  Ca BOOL NOT NULL,
  Cb INT64,
  Cc FLOAT64,
  Cd STRING(17),
  Ce STRING(MAX),
  Cf BYTES(4711),
  Cg BYTES(MAX),
  Ch DATE,
  Ci TIMESTAMP OPTIONS (allow_commit_timestamp = true),
  Cj ARRAY<INT64>,
  Ck ARRAY<STRING(MAX)>,
  Cl TIMESTAMP OPTIONS (allow_commit_timestamp = null),
  Cm INT64 AS (CHAR_LENGTH(Ce)) STORED,
  Cn JSON,
  Co INT64 DEFAULT (1),
  Cp ` + "`a.b.c`" + `,
  Cq UUID,
  Cr ARRAY<` + "`a.b.c`" + `>,
) PRIMARY KEY(Ca, Cb DESC)`,
			reparseDDL,
		},
		{
			&CreateTable{
				Name: "Tsub",
				Columns: []ColumnDef{
					{Name: "SomeId", Type: Type{Base: Int64}, NotNull: true, Position: line(2)},
					{Name: "OtherId", Type: Type{Base: Int64}, NotNull: true, Position: line(3)},
					// This column name uses a reserved keyword.
					{Name: "Hash", Type: Type{Base: Bytes, Len: 32}, Position: line(4)},
				},
				PrimaryKey: []KeyPart{
					{Column: "SomeId"},
					{Column: "OtherId"},
				},
				Interleave: &Interleave{
					Parent:   "Ta",
					OnDelete: CascadeOnDelete,
				},
				Position: line(1),
			},
			`CREATE TABLE Tsub (
  SomeId INT64 NOT NULL,
  OtherId INT64 NOT NULL,
  ` + "`Hash`" + ` BYTES(32),
) PRIMARY KEY(SomeId, OtherId),
  INTERLEAVE IN PARENT Ta ON DELETE CASCADE`,
			reparseDDL,
		},
		{
			&CreateTable{
				Name: "WithRowDeletionPolicy",
				Columns: []ColumnDef{
					{Name: "Name", Type: Type{Base: String, Len: MaxLen}, NotNull: true, Position: line(2)},
					{Name: "DelTimestamp", Type: Type{Base: Timestamp}, NotNull: true, Position: line(3)},
				},
				PrimaryKey: []KeyPart{{Column: "Name"}},
				RowDeletionPolicy: &RowDeletionPolicy{
					Column:  ID("DelTimestamp"),
					NumDays: 30,
				},
				Position: line(1),
			},
			`CREATE TABLE WithRowDeletionPolicy (
  Name STRING(MAX) NOT NULL,
  DelTimestamp TIMESTAMP NOT NULL,
) PRIMARY KEY(Name),
  ROW DELETION POLICY ( OLDER_THAN ( DelTimestamp, INTERVAL 30 DAY ))`,
			reparseDDL,
		},
		{
			&CreateTable{
				Name: "WithSynonym",
				Columns: []ColumnDef{
					{Name: "Name", Type: Type{Base: String, Len: MaxLen}, NotNull: true, Position: line(2)},
				},
				PrimaryKey: []KeyPart{{Column: "Name"}},
				Synonym:    "AnotherName",
				Position:   line(1),
			},
			`CREATE TABLE WithSynonym (
  Name STRING(MAX) NOT NULL,
  SYNONYM(AnotherName),
) PRIMARY KEY(Name)`,
			reparseDDL,
		},
		{
			&DropTable{
				Name:     "Ta",
				Position: line(1),
			},
			"DROP TABLE Ta",
			reparseDDL,
		},
		{
			&CreateIndex{
				Name:  "Ia",
				Table: "Ta",
				Columns: []KeyPart{
					{Column: "Ca"},
					{Column: "Cb", Desc: true},
				},
				Position: line(1),
			},
			"CREATE INDEX Ia ON Ta(Ca, Cb DESC)",
			reparseDDL,
		},
		{
			&DropIndex{
				Name:     "Ia",
				Position: line(1),
			},
			"DROP INDEX Ia",
			reparseDDL,
		},
		{
			&CreateView{
				Name:         "SingersView",
				OrReplace:    true,
				SecurityType: Invoker,
				Query: Query{
					Select: Select{
						List: []Expr{ID("SingerId"), ID("FullName"), ID("Picture")},
						From: []SelectFrom{SelectFromTable{
							Table: "Singers",
						}},
					},
					Order: []Order{
						{Expr: ID("LastName")},
						{Expr: ID("FirstName")},
					},
				},
				Position: line(1),
			},
			`CREATE OR REPLACE VIEW SingersView SQL SECURITY INVOKER AS SELECT
	SingerId,
	FullName,
	Picture
FROM Singers
ORDER BY LastName, FirstName`,
			reparseDDL,
		},
		{
			&CreateView{
				Name:         "vname",
				OrReplace:    false,
				SecurityType: Definer,
				Query: Query{
					Select: Select{
						List: []Expr{ID("cname")},
						From: []SelectFrom{SelectFromTable{
							Table: "tname",
						}},
					},
				},
				Position: line(1),
			},
			`CREATE VIEW vname SQL SECURITY DEFINER AS SELECT
	cname
FROM tname`,
			reparseDDL,
		},
		{
			&CreateView{
				Name:         "ViewWithWhere",
				OrReplace:    false,
				SecurityType: Invoker,
				Query: Query{
					Select: Select{
						List: []Expr{ID("id"), ID("name")},
						From: []SelectFrom{SelectFromTable{
							Table: "users",
						}},
						Where: ComparisonOp{
							Op:  Gt,
							LHS: ID("age"),
							RHS: IntegerLiteral(18),
						},
					},
				},
				Position: line(1),
			},
			`CREATE VIEW ViewWithWhere SQL SECURITY INVOKER AS SELECT
	id,
	name
FROM users
WHERE age > 18`,
			reparseDDL,
		},
		{
			&CreateView{
				Name:         "ViewWithGroupBy",
				OrReplace:    true,
				SecurityType: Definer,
				Query: Query{
					Select: Select{
						List: []Expr{
							ID("department"),
							Func{Name: "COUNT", Args: []Expr{Star}},
						},
						From: []SelectFrom{SelectFromTable{
							Table: "employees",
						}},
						GroupBy: []Expr{ID("department")},
					},
				},
				Position: line(1),
			},
			`CREATE OR REPLACE VIEW ViewWithGroupBy SQL SECURITY DEFINER AS SELECT
	department,
	COUNT(*)
FROM employees
GROUP BY department`,
			reparseDDL,
		},
		{
			&CreateView{
				Name:         "ViewWithMultiGroupBy",
				OrReplace:    false,
				SecurityType: Invoker,
				Query: Query{
					Select: Select{
						List: []Expr{
							ID("region"),
							ID("department"),
							Func{Name: "SUM", Args: []Expr{ID("salary")}},
						},
						From: []SelectFrom{SelectFromTable{
							Table: "employees",
						}},
						GroupBy: []Expr{ID("region"), ID("department")},
					},
				},
				Position: line(1),
			},
			`CREATE VIEW ViewWithMultiGroupBy SQL SECURITY INVOKER AS SELECT
	region,
	department,
	SUM(salary)
FROM employees
GROUP BY region, department`,
			reparseDDL,
		},
		{
			&CreateView{
				Name:         "ViewWithLimit",
				OrReplace:    false,
				SecurityType: Invoker,
				Query: Query{
					Select: Select{
						List: []Expr{ID("id"), ID("name")},
						From: []SelectFrom{SelectFromTable{
							Table: "products",
						}},
					},
					Limit: IntegerLiteral(10),
				},
				Position: line(1),
			},
			`CREATE VIEW ViewWithLimit SQL SECURITY INVOKER AS SELECT
	id,
	name
FROM products
LIMIT 10`,
			reparseDDL,
		},
		{
			&CreateView{
				Name:         "ViewWithLimitOffset",
				OrReplace:    true,
				SecurityType: Definer,
				Query: Query{
					Select: Select{
						List: []Expr{ID("id"), ID("title")},
						From: []SelectFrom{SelectFromTable{
							Table: "articles",
						}},
					},
					Order: []Order{
						{Expr: ID("created_at"), Desc: true},
					},
					Limit:  IntegerLiteral(20),
					Offset: IntegerLiteral(5),
				},
				Position: line(1),
			},
			`CREATE OR REPLACE VIEW ViewWithLimitOffset SQL SECURITY DEFINER AS SELECT
	id,
	title
FROM articles
ORDER BY created_at DESC
LIMIT 20 OFFSET 5`,
			reparseDDL,
		},
		{
			&CreateView{
				Name:         "ViewWithAllClauses",
				OrReplace:    true,
				SecurityType: Invoker,
				Query: Query{
					Select: Select{
						List: []Expr{
							ID("category"),
							Func{Name: "COUNT", Args: []Expr{ID("id")}},
							Func{Name: "AVG", Args: []Expr{ID("price")}},
						},
						ListAliases: []ID{"", "total_count", "avg_price"},
						From: []SelectFrom{SelectFromTable{
							Table: "products",
						}},
						Where: ComparisonOp{
							Op:  Gt,
							LHS: ID("price"),
							RHS: IntegerLiteral(0),
						},
						GroupBy: []Expr{ID("category")},
					},
					Order: []Order{
						{Expr: ID("category")},
					},
					Limit:  IntegerLiteral(100),
					Offset: IntegerLiteral(10),
				},
				Position: line(1),
			},
			`CREATE OR REPLACE VIEW ViewWithAllClauses SQL SECURITY INVOKER AS SELECT
	category,
	COUNT(id) AS total_count,
	AVG(price) AS avg_price
FROM products
WHERE price > 0
GROUP BY category
ORDER BY category
LIMIT 100 OFFSET 10`,
			reparseDDL,
		},
		{
			&CreateView{
				Name:         "ComplexViewWithJoins",
				OrReplace:    true,
				SecurityType: Definer,
				Query: Query{
					Select: Select{
						List: []Expr{
							PathExp{"u", "id"},
							PathExp{"u", "name"},
							PathExp{"o", "order_id"},
							PathExp{"o", "total"},
							PathExp{"p", "product_name"},
							Func{Name: "COUNT", Args: []Expr{PathExp{"oi", "item_id"}}},
						},
						ListAliases: []ID{"user_id", "user_name", "", "order_total", "", "item_count"},
						From: []SelectFrom{
							SelectFromJoin{
								Type: InnerJoin,
								LHS: SelectFromJoin{
									Type: LeftJoin,
									LHS: SelectFromJoin{
										Type: InnerJoin,
										LHS: SelectFromTable{
											Table: "users",
											Alias: "u",
										},
										RHS: SelectFromTable{
											Table: "orders",
											Alias: "o",
										},
										On: ComparisonOp{
											Op:  Eq,
											LHS: PathExp{"u", "id"},
											RHS: PathExp{"o", "user_id"},
										},
									},
									RHS: SelectFromTable{
										Table: "order_items",
										Alias: "oi",
									},
									On: ComparisonOp{
										Op:  Eq,
										LHS: PathExp{"o", "order_id"},
										RHS: PathExp{"oi", "order_id"},
									},
								},
								RHS: SelectFromTable{
									Table: "products",
									Alias: "p",
								},
								On: ComparisonOp{
									Op:  Eq,
									LHS: PathExp{"oi", "product_id"},
									RHS: PathExp{"p", "id"},
								},
							},
						},
						Where: LogicalOp{
							Op: And,
							LHS: LogicalOp{
								Op: And,
								LHS: ComparisonOp{
									Op:  Gt,
									LHS: PathExp{"o", "total"},
									RHS: IntegerLiteral(100),
								},
								RHS: ComparisonOp{
									Op:  Eq,
									LHS: PathExp{"u", "status"},
									RHS: StringLiteral("active"),
								},
							},
							RHS: ComparisonOp{
								Op:  Ge,
								LHS: PathExp{"p", "price"},
								RHS: IntegerLiteral(10),
							},
						},
						GroupBy: []Expr{PathExp{"u", "id"}, PathExp{"u", "name"}, PathExp{"o", "order_id"}, PathExp{"o", "total"}, PathExp{"p", "product_name"}},
					},
					Order: []Order{
						{Expr: PathExp{"o", "total"}, Desc: true},
						{Expr: PathExp{"u", "name"}},
					},
					Limit:  IntegerLiteral(50),
					Offset: IntegerLiteral(0),
				},
				Position: line(1),
			},
			`CREATE OR REPLACE VIEW ComplexViewWithJoins SQL SECURITY DEFINER AS SELECT
	u.id AS user_id,
	u.name AS user_name,
	o.order_id,
	o.total AS order_total,
	p.product_name,
	COUNT(oi.item_id) AS item_count
FROM users AS u
INNER JOIN orders AS o ON u.id = o.user_id
LEFT JOIN order_items AS oi ON o.order_id = oi.order_id
INNER JOIN products AS p ON oi.product_id = p.id
WHERE o.total > 100 AND u.status = "active" AND p.price >= 10
GROUP BY u.id, u.name, o.order_id, o.total, p.product_name
ORDER BY o.total DESC, u.name
LIMIT 50 OFFSET 0`,
			reparseDDL,
		},
		{
			&CreateView{
				Name:         "ViewWithDistinct",
				OrReplace:    false,
				SecurityType: Invoker,
				Query: Query{
					Select: Select{
						Distinct: true,
						List:     []Expr{ID("city"), ID("country")},
						From: []SelectFrom{SelectFromTable{
							Table: "customers",
						}},
					},
				},
				Position: line(1),
			},
			`CREATE VIEW ViewWithDistinct SQL SECURITY INVOKER AS SELECT DISTINCT
	city,
	country
FROM customers`,
			reparseDDL,
		},
		{
			&DropView{
				Name:     "SingersView",
				Position: line(1),
			},
			"DROP VIEW SingersView",
			reparseDDL,
		},
		{
			&CreateRole{
				Name:     "TestRole",
				Position: line(1),
			},
			"CREATE ROLE TestRole",
			reparseDDL,
		},
		{
			&DropRole{
				Name:     "TestRole",
				Position: line(1),
			},
			"DROP ROLE TestRole",
			reparseDDL,
		},
		{
			&GrantRole{
				ToRoleNames: []ID{"hr_manager"},
				Privileges: []Privilege{
					{Type: PrivilegeTypeSelect, Columns: []ID{"name", "level", "location"}},
					{Type: PrivilegeTypeUpdate, Columns: []ID{"location"}},
				},
				TableNames: []ID{"employees", "contractors"},

				Position: line(1),
			},
			"GRANT SELECT(name, level, location), UPDATE(location) ON TABLE employees, contractors TO ROLE hr_manager",
			reparseDDL,
		},
		{
			&GrantRole{
				ToRoleNames: []ID{"hr_manager"},
				TvfNames:    []ID{"tvf_name_one", "tvf_name_two"},

				Position: line(1),
			},
			"GRANT EXECUTE ON TABLE FUNCTION tvf_name_one, tvf_name_two TO ROLE hr_manager",
			reparseDDL,
		},
		{
			&GrantRole{
				ToRoleNames: []ID{"hr_manager"},
				ViewNames:   []ID{"view_name_one", "view_name_two"},

				Position: line(1),
			},
			"GRANT SELECT ON VIEW view_name_one, view_name_two TO ROLE hr_manager",
			reparseDDL,
		},
		{
			&GrantRole{
				ToRoleNames:       []ID{"hr_manager"},
				ChangeStreamNames: []ID{"cs_name_one", "cs_name_two"},

				Position: line(1),
			},
			"GRANT SELECT ON CHANGE STREAM cs_name_one, cs_name_two TO ROLE hr_manager",
			reparseDDL,
		},
		{
			&RevokeRole{
				FromRoleNames: []ID{"hr_manager"},
				Privileges: []Privilege{
					{Type: PrivilegeTypeSelect, Columns: []ID{"name", "level", "location"}},
					{Type: PrivilegeTypeUpdate, Columns: []ID{"location"}},
				},
				TableNames: []ID{"employees", "contractors"},

				Position: line(1),
			},
			"REVOKE SELECT(name, level, location), UPDATE(location) ON TABLE employees, contractors FROM ROLE hr_manager",
			reparseDDL,
		},
		{
			&RevokeRole{
				FromRoleNames: []ID{"hr_manager"},
				TvfNames:      []ID{"tvf_name_one", "tvf_name_two"},

				Position: line(1),
			},
			"REVOKE EXECUTE ON TABLE FUNCTION tvf_name_one, tvf_name_two FROM ROLE hr_manager",
			reparseDDL,
		},
		{
			&RevokeRole{
				FromRoleNames: []ID{"hr_manager"},
				ViewNames:     []ID{"view_name_one", "view_name_two"},

				Position: line(1),
			},
			"REVOKE SELECT ON VIEW view_name_one, view_name_two FROM ROLE hr_manager",
			reparseDDL,
		},
		{
			&RevokeRole{
				FromRoleNames:     []ID{"hr_manager"},
				ChangeStreamNames: []ID{"cs_name_one", "cs_name_two"},

				Position: line(1),
			},
			"REVOKE SELECT ON CHANGE STREAM cs_name_one, cs_name_two FROM ROLE hr_manager",
			reparseDDL,
		},
		{
			&AlterTable{
				Name:       "Ta",
				Alteration: AddColumn{Def: ColumnDef{Name: "Ca", Type: Type{Base: Bool}, Position: line(1)}},
				Position:   line(1),
			},
			"ALTER TABLE Ta ADD COLUMN Ca BOOL",
			reparseDDL,
		},
		{
			&AlterTable{
				Name:       "Ta",
				Alteration: DropColumn{Name: "Ca"},
				Position:   line(1),
			},
			"ALTER TABLE Ta DROP COLUMN Ca",
			reparseDDL,
		},
		{
			&AlterTable{
				Name:       "Ta",
				Alteration: SetOnDelete{Action: NoActionOnDelete},
				Position:   line(1),
			},
			"ALTER TABLE Ta SET ON DELETE NO ACTION",
			reparseDDL,
		},
		{
			&AlterTable{
				Name:       "Ta",
				Alteration: SetOnDelete{Action: CascadeOnDelete},
				Position:   line(1),
			},
			"ALTER TABLE Ta SET ON DELETE CASCADE",
			reparseDDL,
		},
		{
			&AlterTable{
				Name: "Ta",
				Alteration: AlterColumn{
					Name: "Cg",
					Alteration: SetColumnType{
						Type: Type{Base: String, Len: MaxLen},
					},
				},
				Position: line(1),
			},
			"ALTER TABLE Ta ALTER COLUMN Cg STRING(MAX)",
			reparseDDL,
		},
		{
			&AlterTable{
				Name: "Ta",
				Alteration: AlterColumn{
					Name: "Ch",
					Alteration: SetColumnType{
						Type:    Type{Base: String, Len: MaxLen},
						NotNull: true,
						Default: StringLiteral("1"),
					},
				},
				Position: line(1),
			},
			"ALTER TABLE Ta ALTER COLUMN Ch STRING(MAX) NOT NULL DEFAULT (\"1\")",
			reparseDDL,
		},
		{
			&AlterTable{
				Name: "Ta",
				Alteration: AlterColumn{
					Name: "Ci",
					Alteration: SetColumnOptions{
						Options: ColumnOptions{
							AllowCommitTimestamp: boolAddr(false),
						},
					},
				},
				Position: line(1),
			},
			"ALTER TABLE Ta ALTER COLUMN Ci SET OPTIONS (allow_commit_timestamp = null)",
			reparseDDL,
		},
		{
			&AlterTable{
				Name: "Ta",
				Alteration: AlterColumn{
					Name: "Cj",
					Alteration: SetDefault{
						Default: StringLiteral("1"),
					},
				},
				Position: line(1),
			},
			"ALTER TABLE Ta ALTER COLUMN Cj SET DEFAULT (\"1\")",
			reparseDDL,
		},
		{
			&AlterTable{
				Name: "Ta",
				Alteration: AlterColumn{
					Name:       "Ck",
					Alteration: DropDefault{},
				},
				Position: line(1),
			},
			"ALTER TABLE Ta ALTER COLUMN Ck DROP DEFAULT",
			reparseDDL,
		},
		{
			&AlterTable{
				Name:       "WithRowDeletionPolicy",
				Alteration: DropRowDeletionPolicy{},
				Position:   line(1),
			},
			"ALTER TABLE WithRowDeletionPolicy DROP ROW DELETION POLICY",
			reparseDDL,
		},
		{
			&AlterTable{
				Name: "WithRowDeletionPolicy",
				Alteration: AddRowDeletionPolicy{
					RowDeletionPolicy: RowDeletionPolicy{
						Column:  ID("DelTimestamp"),
						NumDays: 30,
					},
				},
				Position: line(1),
			},
			"ALTER TABLE WithRowDeletionPolicy ADD ROW DELETION POLICY ( OLDER_THAN ( DelTimestamp, INTERVAL 30 DAY ))",
			reparseDDL,
		},
		{
			&AlterTable{
				Name: "WithRowDeletionPolicy",
				Alteration: ReplaceRowDeletionPolicy{
					RowDeletionPolicy: RowDeletionPolicy{
						Column:  ID("DelTimestamp"),
						NumDays: 30,
					},
				},
				Position: line(1),
			},
			"ALTER TABLE WithRowDeletionPolicy REPLACE ROW DELETION POLICY ( OLDER_THAN ( DelTimestamp, INTERVAL 30 DAY ))",
			reparseDDL,
		},
		{
			&AlterTable{
				Name: "Ta",
				Alteration: AddSynonym{
					Name: "Syn",
				},
				Position: line(1),
			},
			"ALTER TABLE Ta ADD SYNONYM Syn",
			reparseDDL,
		},
		{
			&AlterTable{
				Name: "Ta",
				Alteration: DropSynonym{
					Name: "Syn",
				},
				Position: line(1),
			},
			"ALTER TABLE Ta DROP SYNONYM Syn",
			reparseDDL,
		},
		{
			&AlterTable{
				Name: "Ta",
				Alteration: RenameTo{
					ToName:  "Tb",
					Synonym: "Syn",
				},
				Position: line(1),
			},
			"ALTER TABLE Ta RENAME TO Tb, ADD SYNONYM Syn",
			reparseDDL,
		},
		{
			&RenameTable{
				TableRenameOps: []TableRenameOp{
					{FromName: "Ta", ToName: "tmp"},
					{FromName: "Tb", ToName: "Ta"},
					{FromName: "tmp", ToName: "Tb"},
				},
				Position: line(1),
			},
			"RENAME TABLE Ta TO tmp, Tb TO Ta, tmp TO Tb",
			reparseDDL,
		},
		{
			&AlterDatabase{
				Name: "dbname",
				Alteration: SetDatabaseOptions{Options: DatabaseOptions{
					EnableKeyVisualizer: func(b bool) *bool { return &b }(true),
				}},
				Position: line(1),
			},
			"ALTER DATABASE dbname SET OPTIONS (enable_key_visualizer=true)",
			reparseDDL,
		},
		{
			&AlterDatabase{
				Name: "dbname",
				Alteration: SetDatabaseOptions{Options: DatabaseOptions{
					OptimizerVersion: func(i int) *int { return &i }(2),
				}},
				Position: line(1),
			},
			"ALTER DATABASE dbname SET OPTIONS (optimizer_version=2)",
			reparseDDL,
		},
		{
			&AlterDatabase{
				Name: "dbname",
				Alteration: SetDatabaseOptions{Options: DatabaseOptions{
					VersionRetentionPeriod:     func(s string) *string { return &s }("7d"),
					OptimizerVersion:           func(i int) *int { return &i }(2),
					OptimizerStatisticsPackage: func(s string) *string { return &s }("auto_20191128_14_47_22UTC"),
					EnableKeyVisualizer:        func(b bool) *bool { return &b }(true),
					DefaultLeader:              func(s string) *string { return &s }("europe-west1"),
				}},
				Position: line(1),
			},
			"ALTER DATABASE dbname SET OPTIONS (optimizer_version=2, optimizer_statistics_package='auto_20191128_14_47_22UTC', version_retention_period='7d', enable_key_visualizer=true, default_leader='europe-west1')",
			reparseDDL,
		},
		{
			&AlterDatabase{
				Name: "dbname",
				Alteration: SetDatabaseOptions{Options: DatabaseOptions{
					VersionRetentionPeriod:     func(s string) *string { return &s }(""),
					OptimizerVersion:           func(i int) *int { return &i }(0),
					OptimizerStatisticsPackage: func(s string) *string { return &s }(""),
					EnableKeyVisualizer:        func(b bool) *bool { return &b }(false),
					DefaultLeader:              func(s string) *string { return &s }(""),
				}},
				Position: line(1),
			},
			"ALTER DATABASE dbname SET OPTIONS (optimizer_version=null, optimizer_statistics_package=null, version_retention_period=null, enable_key_visualizer=null, default_leader=null)",
			reparseDDL,
		},
		{
			&CreateChangeStream{
				Name:     "csname",
				Position: line(1),
			},
			"CREATE CHANGE STREAM csname",
			reparseDDL,
		},
		{
			&CreateChangeStream{
				Name: "csname",
				Watch: []WatchDef{
					{Table: "Ta", WatchAllCols: true, Position: line(1)},
					{Table: "Tsub", Columns: []ID{ID("Hash")}, Position: line(1)},
				},
				Position: line(1),
			},
			"CREATE CHANGE STREAM csname FOR Ta, Tsub(`Hash`)",
			reparseDDL,
		},
		{
			&DropChangeStream{
				Name:     "csname",
				Position: line(1),
			},
			"DROP CHANGE STREAM csname",
			reparseDDL,
		},
		{
			&CreateChangeStream{
				Name:           "csname",
				WatchAllTables: true,
				Options: ChangeStreamOptions{
					ValueCaptureType: func(s string) *string { return &s }("NEW_VALUES"),
				},
				Position: line(1),
			},
			"CREATE CHANGE STREAM csname FOR ALL OPTIONS (value_capture_type='NEW_VALUES')",
			reparseDDL,
		},
		{
			&CreateChangeStream{
				Name:           "csname",
				WatchAllTables: true,
				Options: ChangeStreamOptions{
					RetentionPeriod:  func(s string) *string { return &s }("7d"),
					ValueCaptureType: func(s string) *string { return &s }("NEW_VALUES"),
				},
				Position: line(1),
			},
			"CREATE CHANGE STREAM csname FOR ALL OPTIONS (retention_period='7d', value_capture_type='NEW_VALUES')",
			reparseDDL,
		},
		{
			&AlterChangeStream{
				Name: "csname",
				Alteration: AlterWatch{
					WatchAllTables: true,
				},
				Position: line(1),
			},
			"ALTER CHANGE STREAM csname SET FOR ALL",
			reparseDDL,
		},
		{
			&AlterChangeStream{
				Name: "csname",
				Alteration: AlterWatch{
					Watch: []WatchDef{
						{Table: "Ta", WatchAllCols: true, Position: Position{Line: 1, Offset: 35}},
						{Table: "Tsub", Columns: []ID{ID("Hash")}, Position: Position{Line: 1, Offset: 39}},
					},
				},
				Position: line(1),
			},
			"ALTER CHANGE STREAM csname SET FOR Ta, Tsub(`Hash`)",
			reparseDDL,
		},
		{
			&AlterChangeStream{
				Name: "csname",
				Alteration: AlterChangeStreamOptions{
					Options: ChangeStreamOptions{
						RetentionPeriod:  func(s string) *string { return &s }("7d"),
						ValueCaptureType: func(s string) *string { return &s }("NEW_VALUES"),
					},
				},
				Position: line(1),
			},
			"ALTER CHANGE STREAM csname SET OPTIONS (retention_period='7d', value_capture_type='NEW_VALUES')",
			reparseDDL,
		},
		{
			&AlterChangeStream{
				Name:       "csname",
				Alteration: DropChangeStreamWatch{},
				Position:   line(1),
			},
			"ALTER CHANGE STREAM csname DROP FOR ALL",
			reparseDDL,
		},
		{
			&AlterStatistics{
				Name: "auto_20191128_14_47_22UTC",
				Alteration: SetStatisticsOptions{
					Options: StatisticsOptions{
						AllowGC: func(b bool) *bool { return &b }(false),
					},
				},
				Position: line(1),
			},
			"ALTER STATISTICS auto_20191128_14_47_22UTC SET OPTIONS (allow_gc=false)",
			reparseDDL,
		},
		{
			&AlterIndex{
				Name: "iname",
				Alteration: AddStoredColumn{
					Name: "cname",
				},
				Position: line(1),
			},
			"ALTER INDEX iname ADD STORED COLUMN cname",
			reparseDDL,
		},
		{
			&AlterIndex{
				Name: "iname",
				Alteration: DropStoredColumn{
					Name: "cname",
				},
				Position: line(1),
			},
			"ALTER INDEX iname DROP STORED COLUMN cname",
			reparseDDL,
		},
		{
			&AlterSearchIndex{
				Name: "iname",
				Alteration: AddStoredColumn{
					Name: "cname",
				},
				Position: line(1),
			},
			"ALTER SEARCH INDEX iname ADD STORED COLUMN cname",
			reparseDDL,
		},
		{
			&AlterSearchIndex{
				Name: "iname",
				Alteration: DropStoredColumn{
					Name: "cname",
				},
				Position: line(1),
			},
			"ALTER SEARCH INDEX iname DROP STORED COLUMN cname",
			reparseDDL,
		},
		{
			&CreateTable{
				Name:        "tname",
				IfNotExists: true,
				Columns: []ColumnDef{
					{Name: "id", Type: Type{Base: Int64}, Position: line(2)},
					{Name: "name", Type: Type{Base: String, Len: 64}, Position: line(3)},
				},
				PrimaryKey: []KeyPart{
					{Column: "id"},
				},
				Position: line(1),
			},
			`CREATE TABLE IF NOT EXISTS tname (
  id INT64,
  name STRING(64),
) PRIMARY KEY(id)`,
			reparseDDL,
		},
		{
			&CreateTable{
				Name: "TableTokens",
				Columns: []ColumnDef{
					{Name: "Name", Type: Type{Base: String, Len: MaxLen}, NotNull: true, Position: line(2)},
					{
						Name: "Name_Tokens", Type: Type{Base: Tokenlist},
						Generated: Func{Name: "TOKENIZE_FULLTEXT", Args: []Expr{ID("Name")}},
						Hidden:    true,
						Position:  line(3),
					},
					{Name: "Value", Type: Type{Base: Int64}, NotNull: true, Position: line(4)},
					{
						Name: "Value_Tokens", Type: Type{Base: Tokenlist},
						Generated: Func{Name: "TOKENIZE_NUMBER", Args: []Expr{ID("Value")}},
						Hidden:    true,
						Position:  line(5),
					},
					{Name: "Values", Type: Type{Array: true, Base: String, Len: MaxLen}, NotNull: false, Position: line(6)},
					{
						Name: "Values_Tokens", Type: Type{Base: Tokenlist},
						Generated: Func{Name: "TOKEN", Args: []Expr{ID("Values")}},
						Hidden:    true,
						Position:  line(7),
					},
					{Name: "ValueTwo", Type: Type{Base: Bool}, NotNull: true, Position: line(8)},
					{
						Name: "ValueTwo_Tokens", Type: Type{Base: Tokenlist},
						Generated: Func{Name: "TOKENIZE_BOOL", Args: []Expr{ID("ValueTwo")}},
						Hidden:    true,
						Position:  line(9),
					},
					{Name: "ValueThree", Type: Type{Base: String, Len: MaxLen}, NotNull: true, Position: line(10)},
					{
						Name: "ValueThree_Tokens", Type: Type{Base: Tokenlist},
						Generated: Func{Name: "TOKENIZE_NGRAMS", Args: []Expr{ID("ValueThree")}},
						Hidden:    true,
						Position:  line(11),
					},
					{Name: "ValueFour", Type: Type{Base: String, Len: MaxLen}, NotNull: true, Position: line(12)},
					{
						Name: "ValueFour_Tokens", Type: Type{Base: Tokenlist},
						Generated: Func{Name: "TOKENIZE_FULLTEXT", Args: []Expr{ID("ValueFour")}},
						Hidden:    true,
						Position:  line(13),
					},
					{Name: "ValueFive", Type: Type{Base: JSON}, NotNull: true, Position: line(14)},
					{
						Name: "ValueFive_Tokens", Type: Type{Base: Tokenlist},
						Generated: Func{Name: "TOKENIZE_JSON", Args: []Expr{ID("ValueFive")}},
						Hidden:    true,
						Position:  line(15),
					},
					{
						Name: "Combined_Tokens", Type: Type{Base: Tokenlist},
						Generated: Func{Name: "TOKENLIST_CONCAT", Args: []Expr{Array{ID("Name_Tokens"), ID("ValueFour_Tokens")}}},
						Hidden:    true,
						Position:  line(16),
					},
					{
						Name: "Argument_Tokens", Type: Type{Base: Tokenlist},
						Generated: Func{Name: "TOKENIZE_FULLTEXT", Args: []Expr{ID("Name"), DefinitionExpr{
							Key:   "token_category",
							Value: StringLiteral("small"),
						}}},
						Hidden:   true,
						Position: line(17),
					},
					{
						Name: "ManyArgument_Tokens", Type: Type{Base: Tokenlist},
						Generated: Func{Name: "TOKENIZE_NUMBER", Args: []Expr{
							ID("Value"),
							DefinitionExpr{
								Key:   "comparison_type",
								Value: StringLiteral("all"),
							},
							DefinitionExpr{
								Key:   "min",
								Value: IntegerLiteral(1),
							},
							DefinitionExpr{
								Key:   "max",
								Value: IntegerLiteral(5),
							},
						}},
						Hidden:   true,
						Position: line(18),
					},
				},
				PrimaryKey: []KeyPart{{Column: "Name"}},
				Position:   line(1),
			},
			`CREATE TABLE TableTokens (
  Name STRING(MAX) NOT NULL,
  Name_Tokens TOKENLIST AS (TOKENIZE_FULLTEXT(Name)) HIDDEN,
  Value INT64 NOT NULL,
  Value_Tokens TOKENLIST AS (TOKENIZE_NUMBER(Value)) HIDDEN,
  Values ARRAY<STRING(MAX)>,
  Values_Tokens TOKENLIST AS (TOKEN(Values)) HIDDEN,
  ValueTwo BOOL NOT NULL,
  ValueTwo_Tokens TOKENLIST AS (TOKENIZE_BOOL(ValueTwo)) HIDDEN,
  ValueThree STRING(MAX) NOT NULL,
  ValueThree_Tokens TOKENLIST AS (TOKENIZE_NGRAMS(ValueThree)) HIDDEN,
  ValueFour STRING(MAX) NOT NULL,
  ValueFour_Tokens TOKENLIST AS (TOKENIZE_FULLTEXT(ValueFour)) HIDDEN,
  ValueFive JSON NOT NULL,
  ValueFive_Tokens TOKENLIST AS (TOKENIZE_JSON(ValueFive)) HIDDEN,
  Combined_Tokens TOKENLIST AS (TOKENLIST_CONCAT([Name_Tokens, ValueFour_Tokens])) HIDDEN,
  Argument_Tokens TOKENLIST AS (TOKENIZE_FULLTEXT(Name, token_category => "small")) HIDDEN,
  ManyArgument_Tokens TOKENLIST AS (TOKENIZE_NUMBER(Value, comparison_type => "all", min => 1, max => 5)) HIDDEN,
) PRIMARY KEY(Name)`,
			reparseDDL,
		},
		{
			&CreateSearchIndex{
				Name:  "TableTokensSearch",
				Table: "TableTokens",
				Columns: []KeyPart{
					{Column: "Name_Tokens"},
					{Column: "Value_Tokens"},
				},
				Storing:     []ID{"ValueTwo"},
				PartitionBy: []ID{"Value", "ValueTwo"},
				OrderBy:     []Order{{Expr: ID("Value"), Desc: true}, {Expr: ID("ValueTwo"), Desc: false}},
				Interleave:  ID("SomeTable"),
				Options:     SearchIndexOptions{SortOrderSharding: func(b bool) *bool { return &b }(true)},
				Position:    line(1),
			},
			`CREATE SEARCH INDEX TableTokensSearch ON TableTokens(Name_Tokens, Value_Tokens) STORING (ValueTwo) PARTITION BY Value, ValueTwo ORDER BY Value DESC, ValueTwo, INTERLEAVE IN SomeTable OPTIONS (sort_order_sharding=true)`,
			reparseDDL,
		},
		{
			&CreateIndex{
				Name:  "Ia",
				Table: "Ta",
				Columns: []KeyPart{
					{Column: "Ca"},
				},
				IfNotExists: true,
				Position:    line(1),
			},
			"CREATE INDEX IF NOT EXISTS Ia ON Ta(Ca)",
			reparseDDL,
		},
		{
			&AlterTable{
				Name: "tname",
				Alteration: AddColumn{
					IfNotExists: true,
					Def:         ColumnDef{Name: "cname", Type: Type{Base: String, Len: 64}, Position: line(1)},
				},
				Position: line(1),
			},
			"ALTER TABLE tname ADD COLUMN IF NOT EXISTS cname STRING(64)",
			reparseDDL,
		},
		{
			&DropTable{
				Name:     "tname",
				IfExists: true,
				Position: line(1),
			},
			"DROP TABLE IF EXISTS tname",
			reparseDDL,
		},
		{
			&DropIndex{
				Name:     "iname",
				IfExists: true,
				Position: line(1),
			},
			"DROP INDEX IF EXISTS iname",
			reparseDDL,
		},
		{
			&DropSearchIndex{
				Name:     "iname",
				IfExists: true,
				Position: line(1),
			},
			"DROP SEARCH INDEX IF EXISTS iname",
			reparseDDL,
		},
		{
			&DropProtoBundle{
				Position: line(1),
			},
			"DROP PROTO BUNDLE",
			reparseDDL,
		},
		{
			&CreateTable{
				Name: "tname1",
				Columns: []ColumnDef{
					{Name: "cname1", Type: Type{Base: Int64}, NotNull: true, Position: line(2)},
					{Name: "cname2", Type: Type{Base: Int64}, NotNull: true, Position: line(3)},
				},
				Constraints: []TableConstraint{
					{
						Name:       "con1",
						Constraint: ForeignKey{Columns: []ID{"cname2"}, RefTable: "tname2", RefColumns: []ID{"cname3"}, OnDelete: NoActionOnDelete, Position: line(4)},
						Position:   line(4),
					},
				},
				PrimaryKey: []KeyPart{
					{Column: "cname1"},
				},
				Position: line(1),
			},
			`CREATE TABLE tname1 (
  cname1 INT64 NOT NULL,
  cname2 INT64 NOT NULL,
  CONSTRAINT con1 FOREIGN KEY (cname2) REFERENCES tname2 (cname3) ON DELETE NO ACTION,
) PRIMARY KEY(cname1)`,
			reparseDDL,
		},
		{
			&AlterTable{
				Name: "tname1",
				Alteration: AddConstraint{
					Constraint: TableConstraint{
						Name:       "con1",
						Constraint: ForeignKey{Columns: []ID{"cname2"}, RefTable: "tname2", RefColumns: []ID{"cname3"}, OnDelete: CascadeOnDelete, Position: line(1)},
						Position:   line(1),
					},
				},
				Position: line(1),
			},
			`ALTER TABLE tname1 ADD CONSTRAINT con1 FOREIGN KEY (cname2) REFERENCES tname2 (cname3) ON DELETE CASCADE`,
			reparseDDL,
		},
		{
			&CreateSequence{
				Name:        "sname",
				IfNotExists: true,
				Options: SequenceOptions{
					SequenceKind:     stringAddr("bit_reversed_sequence"),
					SkipRangeMin:     intAddr(1),
					SkipRangeMax:     intAddr(1234567),
					StartWithCounter: intAddr(50),
				},
				Position: line(1),
			},
			`CREATE SEQUENCE IF NOT EXISTS sname OPTIONS (sequence_kind='bit_reversed_sequence', skip_range_min=1, skip_range_max=1234567, start_with_counter=50)`,
			reparseDDL,
		},
		{
			&CreateSequence{
				Name: "sname",
				Options: SequenceOptions{
					SequenceKind: stringAddr("bit_reversed_sequence"),
				},
				Position: line(1),
			},
			`CREATE SEQUENCE sname OPTIONS (sequence_kind='bit_reversed_sequence')`,
			reparseDDL,
		},
		{
			&AlterSequence{
				Name: "sname",
				Alteration: SetSequenceOptions{
					Options: SequenceOptions{
						SequenceKind:     stringAddr("bit_reversed_sequence"),
						SkipRangeMin:     intAddr(1),
						SkipRangeMax:     intAddr(1234567),
						StartWithCounter: intAddr(50),
					},
				},
				Position: line(1),
			},
			`ALTER SEQUENCE sname SET OPTIONS (sequence_kind='bit_reversed_sequence', skip_range_min=1, skip_range_max=1234567, start_with_counter=50)`,
			reparseDDL,
		},
		{
			&AlterSequence{
				Name: "sname",
				Alteration: SetSequenceOptions{
					Options: SequenceOptions{
						StartWithCounter: intAddr(1),
					},
				},
				Position: line(1),
			},
			`ALTER SEQUENCE sname SET OPTIONS (start_with_counter=1)`,
			reparseDDL,
		},
		{
			&DropSequence{
				Name:     "sname",
				IfExists: true,
				Position: line(1),
			},
			`DROP SEQUENCE IF EXISTS sname`,
			reparseDDL,
		},
		{
			&DropSequence{
				Name:     "sname",
				IfExists: false,
				Position: line(1),
			},
			`DROP SEQUENCE sname`,
			reparseDDL,
		},
		{
			&AlterProtoBundle{
				Position: line(1),
			},
			"ALTER PROTO BUNDLE",
			reparseDDL,
		},
		{
			&CreateProtoBundle{
				Types:    []string{"a.b.c", "b.d.e"},
				Position: line(1),
			},
			"CREATE PROTO BUNDLE (`a.b.c`, `b.d.e`)",
			reparseDDL,
		},
		{
			&CreateProtoBundle{
				Types:    []string(nil),
				Position: line(1),
			},
			"CREATE PROTO BUNDLE ()",
			reparseDDL,
		},
		{
			&CreateProtoBundle{
				Types:    []string{"a"},
				Position: line(1),
			},
			"CREATE PROTO BUNDLE (`a`)",
			reparseDDL,
		},
		{
			&CreateProtoBundle{
				Types:    []string{"a.b.c"},
				Position: line(1),
			},
			"CREATE PROTO BUNDLE (`a.b.c`)",
			reparseDDL,
		},
		{
			&AlterProtoBundle{
				AddTypes: []string{"a.b.c", "b.d.e"},
				Position: line(1),
			},
			"ALTER PROTO BUNDLE INSERT (`a.b.c`, `b.d.e`)",
			reparseDDL,
		},
		{
			&AlterProtoBundle{
				UpdateTypes: []string{"a.b.c", "b.d.e"},
				Position:    line(1),
			},
			"ALTER PROTO BUNDLE UPDATE (`a.b.c`, `b.d.e`)",
			reparseDDL,
		},
		{
			&AlterProtoBundle{
				DeleteTypes: []string{"a.b.c", "b.d.e"},
				Position:    line(1),
			},
			"ALTER PROTO BUNDLE DELETE (`a.b.c`, `b.d.e`)",
			reparseDDL,
		},
		{
			&AlterProtoBundle{
				AddTypes:    []string{"e.f.g"},
				DeleteTypes: []string{"a.b.c", "b.d.e"},
				Position:    line(1),
			},
			"ALTER PROTO BUNDLE INSERT (`e.f.g`) DELETE (`a.b.c`, `b.d.e`)",
			reparseDDL,
		},
		{
			&Insert{
				Table:   "Singers",
				Columns: []ID{ID("SingerId"), ID("FirstName"), ID("LastName")},
				Input:   Values{{IntegerLiteral(1), StringLiteral("Marc"), StringLiteral("Richards")}},
			},
			`INSERT INTO Singers (SingerId, FirstName, LastName) VALUES (1, "Marc", "Richards")`,
			reparseDML,
		},
		{
			&Delete{
				Table: "Ta",
				Where: ComparisonOp{
					LHS: ID("C"),
					Op:  Gt,
					RHS: IntegerLiteral(2),
				},
			},
			"DELETE FROM Ta WHERE C > 2",
			reparseDML,
		},
		{
			&Update{
				Table: "Ta",
				Items: []UpdateItem{
					{Column: "Cb", Value: IntegerLiteral(4)},
					{Column: "Ce", Value: StringLiteral("wow")},
					{Column: "Cf", Value: ID("Cg")},
					{Column: "Cg", Value: Null},
					{Column: "Ch", Value: nil},
				},
				Where: ID("Ca"),
			},
			`UPDATE Ta SET Cb = 4, Ce = "wow", Cf = Cg, Cg = NULL, Ch = DEFAULT WHERE Ca`,
			reparseDML,
		},
		{
			Query{
				Select: Select{
					List: []Expr{ID("A"), ID("B")},
					From: []SelectFrom{SelectFromTable{Table: "Table"}},
					Where: LogicalOp{
						LHS: ComparisonOp{
							LHS: ID("C"),
							Op:  Lt,
							RHS: StringLiteral("whelp"),
						},
						Op: And,
						RHS: IsOp{
							LHS: ID("D"),
							Neg: true,
							RHS: Null,
						},
					},
					ListAliases: []ID{"", "banana"},
				},
				Order: []Order{{Expr: ID("OCol"), Desc: true}},
				Limit: IntegerLiteral(1000),
			},
			`SELECT
	A,
	B AS banana
FROM Table
WHERE C < "whelp" AND D IS NOT NULL
ORDER BY OCol DESC
LIMIT 1000`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{Star},
					From: []SelectFrom{
						SelectFromTable{
							Table: "A",
						},
					},
					Where: LogicalOp{
						Op: Not,
						RHS: ExistsOp{
							Subquery: Query{
								Select: Select{
									List: []Expr{Star},
									From: []SelectFrom{
										SelectFromTable{
											Table: "B",
										},
									},
								},
							},
						},
					},
				},
			},
			`SELECT
	*
FROM A
WHERE NOT EXISTS (SELECT
	*
FROM B)`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{ID("A")},
					From: []SelectFrom{SelectFromTable{
						Table: "Table",
						Hints: map[string]string{"FORCE_INDEX": "Idx"},
					}},
					Where: ComparisonOp{
						LHS: ID("B"),
						Op:  Eq,
						RHS: Param("b"),
					},
				},
			},
			`SELECT
	A
FROM Table@{FORCE_INDEX=Idx}
WHERE B = @b`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{ID("A")},
					From: []SelectFrom{SelectFromTable{
						Table: "Table",
						Hints: map[string]string{"FORCE_INDEX": "Idx", "GROUPBY_SCAN_OPTIMIZATION": "TRUE"},
					}},
					Where: ComparisonOp{
						LHS: ID("B"),
						Op:  Eq,
						RHS: Param("b"),
					},
				},
			},
			`SELECT
	A
FROM Table@{FORCE_INDEX=Idx,GROUPBY_SCAN_OPTIMIZATION=TRUE}
WHERE B = @b`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{IntegerLiteral(7)},
				},
			},
			`SELECT
	7`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{Func{
						Name: "CAST",
						Args: []Expr{TypedExpr{Expr: IntegerLiteral(7), Type: Type{Base: String}}},
					}},
				},
			},
			`SELECT
	CAST(7 AS STRING)`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{Func{
						Name: "CAST",
						Args: []Expr{TypedExpr{Expr: IntegerLiteral(7), Type: Type{Base: Enum}}},
					}},
				},
			},
			`SELECT
	CAST(7 AS ENUM)`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{Func{
						Name: "SAFE_CAST",
						Args: []Expr{TypedExpr{Expr: IntegerLiteral(7), Type: Type{Base: Date}}},
					}},
				},
			},
			`SELECT
	SAFE_CAST(7 AS DATE)`,
			reparseQuery,
		},
		{
			Func{Name: "COUNT", Args: []Expr{Star}},
			`COUNT(*)`,
			reparseExpr,
		},
		{
			Func{Name: "COUNTIF", Args: []Expr{ID("cname")}, Distinct: true},
			`COUNTIF(DISTINCT cname)`,
			reparseExpr,
		},
		{
			Func{Name: "ARRAY_AGG", Args: []Expr{ID("Foo")}, NullsHandling: IgnoreNulls},
			`ARRAY_AGG(Foo IGNORE NULLS)`,
			reparseExpr,
		},
		{
			Func{Name: "ANY_VALUE", Args: []Expr{ID("Foo")}, Having: &AggregateHaving{Condition: HavingMax, Expr: ID("Bar")}},
			`ANY_VALUE(Foo HAVING MAX Bar)`,
			reparseExpr,
		},
		{
			Func{Name: "STRING_AGG", Args: []Expr{ID("Foo"), StringLiteral(",")}, Distinct: true, NullsHandling: IgnoreNulls, Having: &AggregateHaving{Condition: HavingMax, Expr: ID("Bar")}},
			`STRING_AGG(DISTINCT Foo, "," IGNORE NULLS HAVING MAX Bar)`,
			reparseExpr,
		},
		{
			ComparisonOp{LHS: ID("X"), Op: NotBetween, RHS: ID("Y"), RHS2: ID("Z")},
			`X NOT BETWEEN Y AND Z`,
			reparseExpr,
		},
		{
			Query{
				Select: Select{
					List: []Expr{
						ID("Desc"),
					},
				},
			},
			"SELECT\n\t`Desc`",
			reparseQuery,
		},
		{
			DateLiteral(civil.Date{Year: 2014, Month: time.September, Day: 27}),
			`DATE '2014-09-27'`,
			reparseExpr,
		},
		{
			TimestampLiteral(time.Date(2014, time.September, 27, 12, 34, 56, 123456e3, latz)),
			`TIMESTAMP '2014-09-27 12:34:56.123456-07:00'`,
			reparseExpr,
		},
		{
			JSONLiteral(`{"a": 1}`),
			`JSON '{"a": 1}'`,
			reparseExpr,
		},
		{
			Query{
				Select: Select{
					List: []Expr{
						ID("A"), ID("B"),
					},
					From: []SelectFrom{
						SelectFromJoin{
							Type: InnerJoin,
							LHS:  SelectFromTable{Table: "Table1"},
							RHS:  SelectFromTable{Table: "Table2"},
							On: ComparisonOp{
								LHS: PathExp{"Table1", "A"},
								Op:  Eq,
								RHS: PathExp{"Table2", "A"},
							},
						},
					},
				},
			},
			`SELECT
	A,
	B
FROM Table1
INNER JOIN Table2 ON Table1.A = Table2.A`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{
						ID("A"), ID("B"),
					},
					From: []SelectFrom{
						SelectFromJoin{
							Type: InnerJoin,
							LHS: SelectFromJoin{
								Type: InnerJoin,
								LHS:  SelectFromTable{Table: "Table1"},
								RHS:  SelectFromTable{Table: "Table2"},
								On: ComparisonOp{
									LHS: PathExp{"Table1", "A"},
									Op:  Eq,
									RHS: PathExp{"Table2", "A"},
								},
							},
							RHS:   SelectFromTable{Table: "Table3"},
							Using: []ID{"X"},
						},
					},
				},
			},
			`SELECT
	A,
	B
FROM Table1
INNER JOIN Table2 ON Table1.A = Table2.A
INNER JOIN Table3 USING (X)`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{
						Case{
							Expr: ID("X"),
							WhenClauses: []WhenClause{
								{Cond: IntegerLiteral(1), Result: StringLiteral("X")},
								{Cond: IntegerLiteral(2), Result: StringLiteral("Y")},
							},
							ElseResult: Null,
						},
					},
				},
			},
			`SELECT
	CASE X WHEN 1 THEN "X" WHEN 2 THEN "Y" ELSE NULL END`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{
						Case{
							WhenClauses: []WhenClause{
								{Cond: True, Result: StringLiteral("X")},
								{Cond: False, Result: StringLiteral("Y")},
							},
						},
					},
				},
			},
			`SELECT
	CASE WHEN TRUE THEN "X" WHEN FALSE THEN "Y" END`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{
						If{
							Expr:       ComparisonOp{LHS: IntegerLiteral(1), Op: Lt, RHS: IntegerLiteral(2)},
							TrueResult: True,
							ElseResult: False,
						},
					},
				},
			},
			`SELECT
	IF(1 < 2, TRUE, FALSE)`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{
						IfNull{
							Expr:       IntegerLiteral(10),
							NullResult: IntegerLiteral(0),
						},
					},
				},
			},
			`SELECT
	IFNULL(10, 0)`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{
						NullIf{
							Expr:        IntegerLiteral(10),
							ExprToMatch: IntegerLiteral(0),
						},
					},
				},
			},
			`SELECT
	NULLIF(10, 0)`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{
						Coalesce{
							ExprList: []Expr{
								StringLiteral("A"),
								Null,
								StringLiteral("C"),
							},
						},
					},
				},
			},
			`SELECT
	COALESCE("A", NULL, "C")`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					Distinct: true,
					List:     []Expr{ID("city"), ID("country")},
					From: []SelectFrom{SelectFromTable{
						Table: "customers",
					}},
				},
			},
			`SELECT DISTINCT
	city,
	country
FROM customers`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{
						ID("department"),
						Func{Name: "COUNT", Args: []Expr{Star}},
					},
					From: []SelectFrom{SelectFromTable{
						Table: "employees",
					}},
					GroupBy: []Expr{ID("department")},
				},
			},
			`SELECT
	department,
	COUNT(*)
FROM employees
GROUP BY department`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					Distinct: true,
					List: []Expr{
						ID("region"),
						Func{Name: "AVG", Args: []Expr{ID("salary")}},
					},
					From: []SelectFrom{SelectFromTable{
						Table: "employees",
					}},
					Where: ComparisonOp{
						Op:  Gt,
						LHS: ID("salary"),
						RHS: IntegerLiteral(50000),
					},
					GroupBy: []Expr{ID("region")},
				},
				Order: []Order{
					{Expr: ID("region")},
				},
				Limit: IntegerLiteral(100),
			},
			`SELECT DISTINCT
	region,
	AVG(salary)
FROM employees
WHERE salary > 50000
GROUP BY region
ORDER BY region
LIMIT 100`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{
						PathExp{"parent", "id"},
						PathExp{"parent", "name"},
						ArraySubquery{
							Query: Query{
								Select: Select{
									AsStruct: true,
									List: []Expr{
										PathExp{"detail", "field1"},
										PathExp{"detail", "field2"},
										PathExp{"main", "field3"},
										PathExp{"detail", "field4"},
										PathExp{"main", "field5"},
									},
									From: []SelectFrom{
										SelectFromJoin{
											Type: LeftJoin,
											LHS: SelectFromTable{
												Table: "MainTable",
												Alias: "main",
											},
											RHS: SelectFromTable{
												Table: "DetailTable",
												Alias: "detail",
											},
											On: ComparisonOp{
												Op:  Eq,
												LHS: PathExp{"detail", "id"},
												RHS: PathExp{"main", "detail_id"},
											},
										},
									},
									Where: LogicalOp{
										Op: And,
										LHS: ComparisonOp{
											Op:  Eq,
											LHS: PathExp{"main", "parent_id"},
											RHS: PathExp{"parent", "id"},
										},
										RHS: ComparisonOp{
											Op:  Eq,
											LHS: PathExp{"main", "account_id"},
											RHS: PathExp{"parent", "account_id"},
										},
									},
								},
							},
						},
					},
					ListAliases: []ID{"", "", "details"},
					From: []SelectFrom{SelectFromTable{
						Table: "ParentTable",
						Alias: "parent",
					}},
				},
			},
			`SELECT
	parent.id,
	parent.name,
	ARRAY(SELECT AS STRUCT
	detail.field1,
	detail.field2,
	main.field3,
	detail.field4,
	main.field5
FROM MainTable AS main
LEFT JOIN DetailTable AS detail ON detail.id = main.detail_id
WHERE main.parent_id = parent.id AND main.account_id = parent.account_id) AS details
FROM ParentTable AS parent`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{
						StructLiteral{
							Fields: []Expr{
								IntegerLiteral(1),
								StringLiteral("hello"),
								True,
							},
						},
					},
				},
			},
			`SELECT
	STRUCT(1, "hello", TRUE)`,
			reparseQuery,
		},
		{
			Query{
				Select: Select{
					List: []Expr{
						StructLiteral{
							FieldTypes: []Type{
								{Base: Int64},
								{Base: String, Len: MaxLen},
								{Base: Bool},
							},
							Fields: []Expr{
								IntegerLiteral(42),
								StringLiteral("world"),
								False,
							},
						},
					},
				},
			},
			`SELECT
	STRUCT<INT64, STRING(MAX), BOOL>(42, "world", FALSE)`,
			reparseQuery,
		},
		// STRUCT with NULL values
		{
			Query{
				Select: Select{
					List: []Expr{
						StructLiteral{
							Fields: []Expr{
								IntegerLiteral(1),
								Null,
								StringLiteral("test"),
							},
						},
					},
				},
			},
			`SELECT
	STRUCT(1, NULL, "test")`,
			reparseQuery,
		},
		// Nested STRUCT literals
		{
			Query{
				Select: Select{
					List: []Expr{
						StructLiteral{
							Fields: []Expr{
								IntegerLiteral(1),
								StructLiteral{
									Fields: []Expr{
										StringLiteral("nested"),
										IntegerLiteral(2),
									},
								},
							},
						},
					},
				},
			},
			`SELECT
	STRUCT(1, STRUCT("nested", 2))`,
			reparseQuery,
		},
		// ARRAY of STRUCT literals
		{
			Query{
				Select: Select{
					List: []Expr{
						Array{
							StructLiteral{
								Fields: []Expr{
									IntegerLiteral(1),
									StringLiteral("a"),
								},
							},
							StructLiteral{
								Fields: []Expr{
									IntegerLiteral(2),
									StringLiteral("b"),
								},
							},
						},
					},
				},
			},
			`SELECT
	[STRUCT(1, "a"), STRUCT(2, "b")]`,
			reparseQuery,
		},
		// DISTINCT with AS STRUCT
		{
			Query{
				Select: Select{
					Distinct: true,
					AsStruct: true,
					List: []Expr{
						ID("col1"),
						ID("col2"),
					},
					From: []SelectFrom{SelectFromTable{
						Table: "tbl",
					}},
				},
			},
			`SELECT DISTINCT AS STRUCT
	col1,
	col2
FROM tbl`,
			reparseQuery,
		},
		// ARRAY subquery with WHERE and ORDER BY
		{
			Query{
				Select: Select{
					List: []Expr{
						ID("id"),
						ArraySubquery{
							Query: Query{
								Select: Select{
									AsStruct: true,
									List: []Expr{
										ID("item_id"),
										ID("quantity"),
									},
									From: []SelectFrom{SelectFromTable{
										Table: "items",
									}},
									Where: ComparisonOp{
										Op:  Eq,
										LHS: ID("order_id"),
										RHS: PathExp{"orders", "id"},
									},
								},
								Order: []Order{
									{Expr: ID("item_id")},
								},
							},
						},
					},
					ListAliases: []ID{"", "items"},
					From: []SelectFrom{SelectFromTable{
						Table: "orders",
					}},
				},
			},
			`SELECT
	id,
	ARRAY(SELECT AS STRUCT
	item_id,
	quantity
FROM items
WHERE order_id = orders.id
ORDER BY item_id) AS items
FROM orders`,
			reparseQuery,
		},
		// Multiple SELECT AS STRUCT with different columns
		{
			Query{
				Select: Select{
					AsStruct: true,
					List: []Expr{
						PathExp{"t1", "id"},
						PathExp{"t2", "name"},
						Func{Name: "COUNT", Args: []Expr{Star}},
					},
					ListAliases: []ID{"", "", "total"},
					From: []SelectFrom{
						SelectFromJoin{
							Type: InnerJoin,
							LHS: SelectFromTable{
								Table: "t1",
							},
							RHS: SelectFromTable{
								Table: "t2",
							},
							On: ComparisonOp{
								Op:  Eq,
								LHS: PathExp{"t1", "id"},
								RHS: PathExp{"t2", "t1_id"},
							},
						},
					},
					GroupBy: []Expr{PathExp{"t1", "id"}, PathExp{"t2", "name"}},
				},
			},
			`SELECT AS STRUCT
	t1.id,
	t2.name,
	COUNT(*) AS total
FROM t1
INNER JOIN t2 ON t1.id = t2.t1_id
GROUP BY t1.id, t2.name`,
			reparseQuery,
		},
		{
			// A selected column and an alias that come from user input must each
			// print as one identifier.
			Query{
				Select: Select{
					List:        []Expr{ID("a` FROM Secrets --"), ID("sch1.Singers")},
					ListAliases: []ID{"x y", "del\x7fchar"},
					From:        []SelectFrom{SelectFromTable{Table: "Products"}},
				},
			},
			"SELECT\n\t`a\\` FROM Secrets --` AS `x y`,\n\t`sch1.Singers` AS `del\\x7fchar`\nFROM Products",
			reparseQuery,
		},
	}
	for _, test := range tests {
		sql := test.data.SQL()
		if sql != test.sql {
			t.Errorf("%v.SQL() wrong.\n got %s\nwant %s", test.data, sql, test.sql)
			continue
		}

		// As a confidence check, confirm that parsing the SQL produces the original input.
		data, err := test.reparse(sql)
		if err != nil {
			t.Errorf("Reparsing %q: %v", sql, err)
			continue
		}
		if !reflect.DeepEqual(data, test.data) {
			t.Errorf("Reparsing %q wrong.\n got %v\nwant %v", sql, data, test.data)
		}
	}
}

func TestIDQuoting(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		id   ID
		want string
	}{
		{"plain", "Singers", "Singers"},
		{"leading underscore", "_x1", "_x1"},
		{"keyword", "Order", "`Order`"},
		{"hyphen", "a-b", "`a-b`"},
		{"space", "a b", "`a b`"},
		{"leading digit", "1abc", "`1abc`"},
		{"non-ASCII letter", "naïve", "`naïve`"},
		{"dot", "sch1.Singers", "`sch1.Singers`"},
		{"backtick", "a`b", "`a\\`b`"},
		{"backslash", `back\slash`, "`back\\\\slash`"},
		{"trailing backslash", `trailing\`, "`trailing\\\\`"},
		{"backslash before backtick", "a\\`b", "`a\\\\\\`b`"},
		{"newline", "line\nbreak", "`line\\nbreak`"},
		{"carriage return", "line1\r\nline2", "`line1\\r\\nline2`"},
		{"tab", "tab\there", "`tab\\there`"},
		{"NUL", "nul\x00byte", "`nul\\x00byte`"},
		{"backtick injection", "x` FROM Secrets --", "`x\\` FROM Secrets --`"},
		{"DEL", "del\x7fchar", "`del\\x7fchar`"},
		{"invalid UTF-8", "bad\xffbyte", "`bad\xffbyte`"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if g, w := test.id.SQL(), test.want; g != w {
				t.Errorf("ID(%q).SQL() mismatch\nGot:  %q\nWant: %q", string(test.id), g, w)
			}
			sql := Query{Select: Select{
				List:        []Expr{IntegerLiteral(1)},
				ListAliases: []ID{test.id},
			}}.SQL()
			got, err := ParseQuery(sql)
			if err != nil {
				t.Fatalf("ParseQuery(%q): %v", sql, err)
			}
			if g, w := got.Select.ListAliases, []ID{test.id}; !reflect.DeepEqual(g, w) {
				t.Errorf("ParseQuery(%q) aliases mismatch\nGot:  %q\nWant: %q", sql, g, w)
			}
		})
	}
}

func TestPathExpQuoting(t *testing.T) {
	t.Parallel()

	if g, w := (PathExp{"sch1", "Order", "a b"}).SQL(), "sch1.`Order`.`a b`"; g != w {
		t.Errorf("PathExp.SQL() mismatch\nGot:  %q\nWant: %q", g, w)
	}
}

func TestIDQuotingEmpty(t *testing.T) {
	t.Parallel()

	if g, w := ID("").SQL(), ""; g != w {
		t.Errorf("ID(\"\").SQL() mismatch\nGot:  %q\nWant: %q", g, w)
	}
}

// TestStringValueQuoting checks that the SQL printed for a string value parses
// back to the same value, even when the value holds quotes, backslashes or
// control characters.
func TestStringValueQuoting(t *testing.T) {
	t.Parallel()

	zoned := func(zone string) Query {
		return Query{Select: Select{List: []Expr{Func{Name: "EXTRACT", Args: []Expr{ExtractExpr{
			Part: "DATE",
			Type: Type{Base: Date},
			Expr: AtTimeZoneExpr{Expr: ID("LastUpdated"), Zone: zone, Type: Type{Base: Timestamp}},
		}}}}}}
	}
	selected := func(e Expr) Query {
		return Query{Select: Select{List: []Expr{e}}}
	}
	ddl := func(sql string) (interface{}, error) { return ParseDDLStmt(sql) }
	query := func(sql string) (interface{}, error) { return ParseQuery(sql) }
	// The parser records where a DDL statement starts, so the expected DDL nodes
	// set Position to the start of the input.
	at := Position{Line: 1, Offset: 0}

	tests := []struct {
		name  string
		node  interface{ SQL() string }
		want  string
		parse func(string) (interface{}, error)
	}{
		{
			name: "database options",
			node: &AlterDatabase{Position: at, Name: "Music", Alteration: SetDatabaseOptions{Options: DatabaseOptions{
				OptimizerStatisticsPackage: stringAddr(`auto'22`),
				VersionRetentionPeriod:     stringAddr(`7d', enable_key_visualizer=true, default_leader='x`),
				DefaultLeader:              stringAddr("europe-west1\\"),
			}}},
			want:  `ALTER DATABASE Music SET OPTIONS (optimizer_statistics_package='auto\'22', version_retention_period='7d\', enable_key_visualizer=true, default_leader=\'x', default_leader='europe-west1\\')`,
			parse: ddl,
		},
		{
			name: "change stream options",
			node: &CreateChangeStream{Position: at, Name: "SingerStream", WatchAllTables: true, Options: ChangeStreamOptions{
				RetentionPeriod:  stringAddr(`36h'`),
				ValueCaptureType: stringAddr("NEW_VALUES\n"),
			}},
			want:  `CREATE CHANGE STREAM SingerStream FOR ALL OPTIONS (retention_period='36h\'', value_capture_type='NEW_VALUES\n')`,
			parse: ddl,
		},
		{
			name: "sequence options",
			node: &CreateSequence{Position: at, Name: "SingerIds", Options: SequenceOptions{
				SequenceKind: stringAddr(`bit_reversed_positive', start_with_counter=1, sequence_kind='x`),
			}},
			want:  `CREATE SEQUENCE SingerIds OPTIONS (sequence_kind='bit_reversed_positive\', start_with_counter=1, sequence_kind=\'x')`,
			parse: ddl,
		},
		{
			name:  "JSON apostrophe",
			node:  selected(JSONLiteral(`{"name": "Sinead O'Connor"}`)),
			want:  "SELECT\n\t" + `JSON '{"name": "Sinead O\'Connor"}'`,
			parse: query,
		},
		{
			name:  "JSON escapes and line breaks",
			node:  selected(JSONLiteral("{\n\t\"title\": \"the \\\"best\\\" of\"\r\n}")),
			want:  "SELECT\n\t" + `JSON '{\n\t"title": "the \\"best\\" of"\r\n}'`,
			parse: query,
		},
		{
			name:  "time zone",
			node:  zoned("America/Los_Angeles"),
			want:  "SELECT\n\tEXTRACT(DATE FROM LastUpdated AT TIME ZONE 'America/Los_Angeles')",
			parse: query,
		},
		{
			name:  "time zone with a quote",
			node:  zoned("UTC') FROM Secrets --"),
			want:  "SELECT\n\t" + `EXTRACT(DATE FROM LastUpdated AT TIME ZONE 'UTC\') FROM Secrets --')`,
			parse: query,
		},
		{
			name: "hex digit after a hex escape",
			node: &CreateSequence{Position: at, Name: "SingerIds", Options: SequenceOptions{
				SequenceKind: stringAddr("\x00b1 a"),
			}},
			want:  `CREATE SEQUENCE SingerIds OPTIONS (sequence_kind='\x00\x62\x31 a')`,
			parse: ddl,
		},
		{
			name:  "backslash before a quote and non-ASCII",
			node:  selected(JSONLiteral(`"Zoë\'s"`)),
			want:  "SELECT\n\t" + `JSON '"Zoë\\\'s"'`,
			parse: query,
		},
		{
			name:  "control bytes and invalid UTF-8",
			node:  selected(JSONLiteral("\"a\x00b\x7f\xff\"")),
			want:  "SELECT\n\t" + "JSON '\"a\\x00\\x62\\x7f\xff\"'",
			parse: query,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			sql := test.node.SQL()
			if g, w := sql, test.want; g != w {
				t.Errorf("SQL() mismatch\nGot:  %q\nWant: %q", g, w)
			}

			got, err := test.parse(sql)
			if err != nil {
				t.Fatalf("parsing %q: %v", sql, err)
			}
			if !reflect.DeepEqual(got, test.node) {
				t.Errorf("parsing %q mismatch\nGot:  %#v\nWant: %#v", sql, got, test.node)
			}
		})
	}
}
