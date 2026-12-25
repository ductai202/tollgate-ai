using System;
using Microsoft.EntityFrameworkCore.Migrations;
using Npgsql.EntityFrameworkCore.PostgreSQL.Metadata;

#nullable disable

namespace Tollgate.ControlPlane.Data.Migrations
{
    /// <inheritdoc />
    public partial class Ledger : Migration
    {
        /// <inheritdoc />
        protected override void Up(MigrationBuilder migrationBuilder)
        {
            migrationBuilder.AddColumn<long>(
                name: "monthly_budget_micro_usd",
                table: "limits",
                type: "bigint",
                nullable: true);

            migrationBuilder.CreateTable(
                name: "usage_entries",
                columns: table => new
                {
                    id = table.Column<long>(type: "bigint", nullable: false)
                        .Annotation("Npgsql:ValueGenerationStrategy", NpgsqlValueGenerationStrategy.IdentityAlwaysColumn),
                    tenant_id = table.Column<string>(type: "text", nullable: false),
                    project_id = table.Column<string>(type: "text", nullable: false),
                    api_key_id = table.Column<string>(type: "text", nullable: false),
                    request_id = table.Column<string>(type: "text", nullable: false),
                    attempt_no = table.Column<int>(type: "integer", nullable: false),
                    kind = table.Column<string>(type: "text", nullable: false),
                    sequence = table.Column<int>(type: "integer", nullable: false),
                    basis = table.Column<string>(type: "text", nullable: false),
                    outcome = table.Column<string>(type: "text", nullable: false),
                    alias = table.Column<string>(type: "text", nullable: false),
                    deployment_id = table.Column<string>(type: "text", nullable: false),
                    price_version = table.Column<long>(type: "bigint", nullable: false),
                    policy_version = table.Column<long>(type: "bigint", nullable: false),
                    estimated_input_tokens = table.Column<long>(type: "bigint", nullable: false),
                    estimated_output_tokens = table.Column<long>(type: "bigint", nullable: false),
                    input_tokens = table.Column<long>(type: "bigint", nullable: false),
                    output_tokens = table.Column<long>(type: "bigint", nullable: false),
                    cost_micro_usd = table.Column<long>(type: "bigint", nullable: false),
                    month = table.Column<string>(type: "text", nullable: false),
                    occurred_at = table.Column<DateTimeOffset>(type: "timestamp with time zone", nullable: false),
                    recorded_at = table.Column<DateTimeOffset>(type: "timestamp with time zone", nullable: false)
                },
                constraints: table =>
                {
                    table.PrimaryKey("PK_usage_entries", x => x.id);
                    table.CheckConstraint("ck_usage_entries_amounts", "kind = 'adjustment' OR (estimated_input_tokens >= 0 AND estimated_output_tokens >= 0 AND input_tokens >= 0 AND output_tokens >= 0 AND cost_micro_usd >= 0)");
                    table.CheckConstraint("ck_usage_entries_attempt", "attempt_no >= 1 AND sequence >= 0");
                    table.CheckConstraint("ck_usage_entries_basis", "basis IN ('estimated', 'provider_reported', 'reconciled')");
                    table.CheckConstraint("ck_usage_entries_kind", "kind IN ('settlement', 'uncertain_hold', 'adjustment')");
                    table.CheckConstraint("ck_usage_entries_month", "month ~ '^[0-9]{6}$'");
                });

            migrationBuilder.CreateTable(
                name: "usage_rejects",
                columns: table => new
                {
                    stream_id = table.Column<string>(type: "text", nullable: false),
                    fields = table.Column<string>(type: "json", nullable: false),
                    reason = table.Column<string>(type: "text", nullable: false),
                    recorded_at = table.Column<DateTimeOffset>(type: "timestamp with time zone", nullable: false)
                },
                constraints: table =>
                {
                    table.PrimaryKey("PK_usage_rejects", x => x.stream_id);
                });

            migrationBuilder.CreateIndex(
                name: "IX_usage_entries_one_charge",
                table: "usage_entries",
                columns: new[] { "request_id", "attempt_no" },
                unique: true,
                filter: "kind <> 'adjustment'");

            migrationBuilder.CreateIndex(
                name: "IX_usage_entries_request_id_attempt_no_kind_sequence",
                table: "usage_entries",
                columns: new[] { "request_id", "attempt_no", "kind", "sequence" },
                unique: true);

            migrationBuilder.CreateIndex(
                name: "IX_usage_entries_tenant_id_month",
                table: "usage_entries",
                columns: new[] { "tenant_id", "month" });

            // Written by hand from here on.
            foreach (var table in new[] { "usage_entries", "usage_rejects" })
            {
                migrationBuilder.Sql($"""
                    ALTER TABLE {table} ENABLE ROW LEVEL SECURITY;
                    ALTER TABLE {table} FORCE ROW LEVEL SECURITY;
                    CREATE POLICY ledger_read ON {table} FOR SELECT USING (current_setting('app.ledger', true) = 'on');
                    CREATE POLICY ledger_add ON {table} FOR INSERT WITH CHECK (current_setting('app.ledger', true) = 'on');
                    GRANT SELECT, INSERT ON {table} TO tollgate_app;
                    """);
            }
            // A tenant can read its usage, but only the recorder adds to it.
            migrationBuilder.Sql("""
                CREATE POLICY tenant_isolation ON usage_entries FOR SELECT
                    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));
                GRANT UPDATE (monthly_budget_micro_usd) ON limits TO tollgate_app;
                """);
        }

        /// <inheritdoc />
        protected override void Down(MigrationBuilder migrationBuilder)
        {
            // The ledger is the only record of what was spent.
            migrationBuilder.Sql("""
                ALTER TABLE usage_entries NO FORCE ROW LEVEL SECURITY;
                ALTER TABLE usage_rejects NO FORCE ROW LEVEL SECURITY;
                DO $$ BEGIN
                    IF EXISTS (SELECT FROM usage_entries) OR EXISTS (SELECT FROM usage_rejects) THEN
                        RAISE EXCEPTION 'Usage was recorded, so this migration cannot be undone without losing the ledger.';
                    END IF;
                END $$;
                """);

            migrationBuilder.DropTable(
                name: "usage_entries");

            migrationBuilder.DropTable(
                name: "usage_rejects");

            migrationBuilder.DropColumn(
                name: "monthly_budget_micro_usd",
                table: "limits");

            // The budgets are gone, so gateways need a new version to notice.
            migrationBuilder.Sql("UPDATE policy_counter SET version = version + 1, changed_at = GREATEST(changed_at, now());");
        }
    }
}
