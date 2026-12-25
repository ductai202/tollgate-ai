using System;
using Microsoft.EntityFrameworkCore.Migrations;
using Npgsql.EntityFrameworkCore.PostgreSQL.Metadata;

#nullable disable

namespace Tollgate.ControlPlane.Data.Migrations
{
    /// <inheritdoc />
    public partial class Limits : Migration
    {
        /// <inheritdoc />
        protected override void Up(MigrationBuilder migrationBuilder)
        {
            migrationBuilder.CreateTable(
                name: "limits",
                columns: table => new
                {
                    scope_type = table.Column<string>(type: "text", nullable: false),
                    scope_id = table.Column<string>(type: "text", nullable: false),
                    tenant_id = table.Column<string>(type: "text", nullable: false),
                    rpm = table.Column<long>(type: "bigint", nullable: true),
                    burst = table.Column<long>(type: "bigint", nullable: true),
                    tpm = table.Column<long>(type: "bigint", nullable: true),
                    concurrency = table.Column<long>(type: "bigint", nullable: true),
                    row_version = table.Column<long>(type: "bigint", nullable: false)
                },
                constraints: table =>
                {
                    table.PrimaryKey("PK_limits", x => new { x.scope_type, x.scope_id });
                    table.CheckConstraint("ck_limits_own_tenant", "scope_type <> 'tenant' OR scope_id = tenant_id");
                    table.CheckConstraint("ck_limits_scope_type", "scope_type IN ('tenant', 'project', 'key')");
                    table.ForeignKey(
                        name: "FK_limits_tenants_tenant_id",
                        column: x => x.tenant_id,
                        principalTable: "tenants",
                        principalColumn: "id",
                        onDelete: ReferentialAction.Restrict);
                });

            migrationBuilder.CreateTable(
                name: "outbox",
                columns: table => new
                {
                    id = table.Column<long>(type: "bigint", nullable: false)
                        .Annotation("Npgsql:ValueGenerationStrategy", NpgsqlValueGenerationStrategy.IdentityAlwaysColumn),
                    topic = table.Column<string>(type: "text", nullable: false),
                    payload = table.Column<string>(type: "jsonb", nullable: false),
                    created_at = table.Column<DateTimeOffset>(type: "timestamp with time zone", nullable: false),
                    sent_at = table.Column<DateTimeOffset>(type: "timestamp with time zone", nullable: true)
                },
                constraints: table =>
                {
                    table.PrimaryKey("PK_outbox", x => x.id);
                    table.CheckConstraint("ck_outbox_topic", "topic IN ('revoked', 'restored')");
                });

            migrationBuilder.CreateIndex(
                name: "IX_limits_tenant_id",
                table: "limits",
                column: "tenant_id");

            migrationBuilder.CreateIndex(
                name: "IX_outbox_unsent",
                table: "outbox",
                column: "id",
                filter: "sent_at IS NULL");

            // Written by hand from here on.
            foreach (var table in new[] { "limits", "outbox" })
            {
                migrationBuilder.Sql($"""
                    ALTER TABLE {table} ENABLE ROW LEVEL SECURITY;
                    ALTER TABLE {table} FORCE ROW LEVEL SECURITY;
                    """);
            }
            // Every change may add a message, but only the relay can see them, because they are of all tenants.
            // The rights on single columns keep anyone from adding a message that looks sent.
            migrationBuilder.Sql("""
                CREATE POLICY tenant_isolation ON limits
                    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));
                CREATE POLICY compiler_read ON limits FOR SELECT USING (current_setting('app.compiler', true) = 'on');
                CREATE POLICY everyone_adds ON outbox FOR INSERT WITH CHECK (true);
                CREATE POLICY relay ON outbox USING (current_setting('app.relay', true) = 'on');
                GRANT SELECT, INSERT, UPDATE (rpm, burst, tpm, concurrency, row_version) ON limits TO tollgate_app;
                GRANT SELECT, INSERT (topic, payload, created_at), UPDATE (sent_at), DELETE ON outbox TO tollgate_app;
                """);
        }

        /// <inheritdoc />
        protected override void Down(MigrationBuilder migrationBuilder)
        {
            migrationBuilder.DropTable(
                name: "limits");

            migrationBuilder.DropTable(
                name: "outbox");

            // The limits are gone, so gateways need a new version to notice.
            migrationBuilder.Sql("UPDATE policy_counter SET version = version + 1, changed_at = GREATEST(changed_at, now());");
        }
    }
}
