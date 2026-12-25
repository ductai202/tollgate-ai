using System;
using Microsoft.EntityFrameworkCore.Migrations;

#nullable disable

namespace Tollgate.ControlPlane.Data.Migrations
{
    /// <inheritdoc />
    public partial class Policy : Migration
    {
        /// <inheritdoc />
        protected override void Up(MigrationBuilder migrationBuilder)
        {
            migrationBuilder.AddColumn<string[]>(
                name: "allowed_aliases",
                table: "tenants",
                type: "text[]",
                nullable: false,
                defaultValue: new string[0]);

            migrationBuilder.AlterColumn<string>(
                name: "tenant_id",
                table: "audit_events",
                type: "text",
                nullable: true,
                oldClrType: typeof(string),
                oldType: "text");

            migrationBuilder.AddColumn<string[]>(
                name: "aliases",
                table: "api_keys",
                type: "text[]",
                nullable: false,
                defaultValue: new string[0]);

            migrationBuilder.AddColumn<long>(
                name: "row_version",
                table: "api_keys",
                type: "bigint",
                nullable: false,
                defaultValue: 1L);

            migrationBuilder.CreateTable(
                name: "policy_counter",
                columns: table => new
                {
                    id = table.Column<int>(type: "integer", nullable: false),
                    version = table.Column<long>(type: "bigint", nullable: false),
                    changed_at = table.Column<DateTimeOffset>(type: "timestamp with time zone", nullable: false)
                },
                constraints: table =>
                {
                    table.PrimaryKey("PK_policy_counter", x => x.id);
                    table.CheckConstraint("ck_policy_counter_one_row", "id = 1");
                });

            migrationBuilder.CreateTable(
                name: "policy_versions",
                columns: table => new
                {
                    version = table.Column<long>(type: "bigint", nullable: false),
                    content = table.Column<string>(type: "jsonb", nullable: false),
                    publisher_issuer = table.Column<string>(type: "text", nullable: false),
                    publisher_subject = table.Column<string>(type: "text", nullable: false),
                    published_at = table.Column<DateTimeOffset>(type: "timestamp with time zone", nullable: false),
                    rolled_back_from = table.Column<long>(type: "bigint", nullable: true)
                },
                constraints: table =>
                {
                    table.PrimaryKey("PK_policy_versions", x => x.version);
                    table.ForeignKey(
                        name: "FK_policy_versions_policy_versions_rolled_back_from",
                        column: x => x.rolled_back_from,
                        principalTable: "policy_versions",
                        principalColumn: "version",
                        onDelete: ReferentialAction.Restrict);
                });

            migrationBuilder.CreateTable(
                name: "routing_draft",
                columns: table => new
                {
                    id = table.Column<string>(type: "text", nullable: false),
                    content = table.Column<string>(type: "jsonb", nullable: false),
                    updated_at = table.Column<DateTimeOffset>(type: "timestamp with time zone", nullable: false),
                    row_version = table.Column<long>(type: "bigint", nullable: false)
                },
                constraints: table =>
                {
                    table.PrimaryKey("PK_routing_draft", x => x.id);
                    table.CheckConstraint("ck_routing_draft_one_row", "id = 'draft'");
                });

            migrationBuilder.CreateIndex(
                name: "IX_policy_versions_rolled_back_from",
                table: "policy_versions",
                column: "rolled_back_from");

            // Written by hand from here on. Version 1 is a snapshot without any routing.
            migrationBuilder.Sql("""
                INSERT INTO policy_counter (id, version, changed_at) VALUES (1, 1, now());
                INSERT INTO routing_draft (id, content, updated_at, row_version)
                    VALUES ('draft', '{"deployments": [], "aliases": []}', now(), 1);
                """);
            foreach (var table in new[] { "policy_counter", "routing_draft", "policy_versions" })
            {
                migrationBuilder.Sql($"""
                    ALTER TABLE {table} ENABLE ROW LEVEL SECURITY;
                    ALTER TABLE {table} FORCE ROW LEVEL SECURITY;
                    """);
            }

            // Every change of a tenant raises the counter, so it is open. The routing is for platform administrators.
            migrationBuilder.Sql("""
                CREATE POLICY everyone ON policy_counter USING (true);
                CREATE POLICY platform ON routing_draft USING (current_setting('app.platform', true) = 'on');
                CREATE POLICY platform ON policy_versions USING (current_setting('app.platform', true) = 'on');
                CREATE POLICY platform_events ON audit_events
                    USING (tenant_id IS NULL AND current_setting('app.platform', true) = 'on');
                """);
            foreach (var table in new[] { "tenants", "projects", "api_keys", "policy_versions" })
            {
                migrationBuilder.Sql($"""
                    CREATE POLICY compiler_read ON {table} FOR SELECT USING (current_setting('app.compiler', true) = 'on');
                    """);
            }
            migrationBuilder.Sql("""
                GRANT SELECT, UPDATE (version, changed_at) ON policy_counter TO tollgate_app;
                GRANT SELECT, UPDATE (content, updated_at, row_version) ON routing_draft TO tollgate_app;
                GRANT SELECT, INSERT ON policy_versions TO tollgate_app;
                GRANT UPDATE (allowed_aliases) ON tenants TO tollgate_app;
                GRANT UPDATE (aliases, row_version) ON api_keys TO tollgate_app;
                """);
        }

        /// <inheritdoc />
        protected override void Down(MigrationBuilder migrationBuilder)
        {
            // The audit log is never deleted, and the old table cannot hold events without a tenant.
            migrationBuilder.Sql("""
                ALTER TABLE audit_events NO FORCE ROW LEVEL SECURITY;
                DO $$ BEGIN
                    IF EXISTS (SELECT FROM audit_events WHERE tenant_id IS NULL) THEN
                        RAISE EXCEPTION 'The routing was used, so this migration cannot be undone without losing audit events.';
                    END IF;
                END $$;
                ALTER TABLE audit_events FORCE ROW LEVEL SECURITY;
                """);
            migrationBuilder.Sql("""
                DROP POLICY compiler_read ON tenants;
                DROP POLICY compiler_read ON projects;
                DROP POLICY compiler_read ON api_keys;
                DROP POLICY platform_events ON audit_events;
                """);

            migrationBuilder.DropTable(
                name: "policy_counter");

            migrationBuilder.DropTable(
                name: "policy_versions");

            migrationBuilder.DropTable(
                name: "routing_draft");

            migrationBuilder.DropColumn(
                name: "allowed_aliases",
                table: "tenants");

            migrationBuilder.DropColumn(
                name: "aliases",
                table: "api_keys");

            migrationBuilder.DropColumn(
                name: "row_version",
                table: "api_keys");

            migrationBuilder.AlterColumn<string>(
                name: "tenant_id",
                table: "audit_events",
                type: "text",
                nullable: false,
                defaultValue: "",
                oldClrType: typeof(string),
                oldType: "text",
                oldNullable: true);
        }
    }
}
