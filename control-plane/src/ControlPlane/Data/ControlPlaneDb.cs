using Microsoft.EntityFrameworkCore;

namespace Tollgate.ControlPlane.Data;

/// <summary>
/// Tenant isolation has two layers here. The query filters below are the first.
/// PostgreSQL row-level security is the second, and it works even if a query
/// ignores the filters. Both follow the tenant given to <see cref="UseTenantAsync"/>.
/// </summary>
public sealed class ControlPlaneDb(DbContextOptions<ControlPlaneDb> options) : DbContext(options)
{
    private string? tenantId;

    public DbSet<Tenant> Tenants => Set<Tenant>();
    public DbSet<Membership> Memberships => Set<Membership>();
    public DbSet<Project> Projects => Set<Project>();
    public DbSet<ApiKey> ApiKeys => Set<ApiKey>();
    public DbSet<Limit> Limits => Set<Limit>();
    public DbSet<OutboxMessage> Outbox => Set<OutboxMessage>();
    public DbSet<AuditEvent> AuditEvents => Set<AuditEvent>();
    public DbSet<RoutingDraft> RoutingDrafts => Set<RoutingDraft>();
    public DbSet<PolicyVersion> PolicyVersions => Set<PolicyVersion>();
    public DbSet<PolicyCounter> PolicyCounters => Set<PolicyCounter>();

    /// <summary>True after a save that changed something a snapshot is made from.</summary>
    public bool PolicyChanged { get; private set; }

    /// <summary>Limits the current transaction to one tenant. The setting ends with it.</summary>
    public async Task UseTenantAsync(string id, CancellationToken cancel)
    {
        RequireTransaction();
        await Database.ExecuteSqlAsync($"SELECT set_config('app.tenant_id', {id}, true)", cancel);
        tenantId = id;
    }

    /// <summary>Lets the current transaction read the list of tenants, and work with the routing and its events.</summary>
    public async Task UsePlatformAsync(CancellationToken cancel)
    {
        RequireTransaction();
        await Database.ExecuteSqlAsync($"SELECT set_config('app.platform', 'on', true)", cancel);
    }

    /// <summary>Lets the current transaction read what a snapshot is made from, of all tenants.</summary>
    public async Task UseCompilerAsync(CancellationToken cancel)
    {
        RequireTransaction();
        await Database.ExecuteSqlAsync($"SELECT set_config('app.compiler', 'on', true)", cancel);
    }

    /// <summary>
    /// Lets the current transaction read the outbox and mark what was sent. PostgreSQL ends the transaction if this
    /// process disappears, for example with its machine. Otherwise its lock could keep every other relay out for hours.
    /// </summary>
    public async Task UseRelayAsync(CancellationToken cancel)
    {
        RequireTransaction();
        await Database.ExecuteSqlAsync(
            $"SELECT set_config('app.relay', 'on', true), set_config('idle_in_transaction_session_timeout', '30s', true)", cancel);
    }

    /// <summary>
    /// Takes the next policy version. Other policy changes wait until this transaction ends,
    /// so versions become visible in order. Call it as late as possible.
    /// </summary>
    public async Task<long> AdvancePolicyAsync(CancellationToken cancel)
    {
        RequireTransaction();
        // The clock is read before the wait for the row, so it can be behind the version before this one.
        var versions = await Database.SqlQuery<long>(
            $"UPDATE policy_counter SET version = version + 1, changed_at = GREATEST(changed_at, {Clock.Now}) RETURNING version").ToListAsync(cancel);
        PolicyChanged = false;
        return versions.Single();
    }

    private void RequireTransaction()
    {
        if (Database.CurrentTransaction is null)
        {
            throw new InvalidOperationException("The tenant setting lasts for one transaction, so one must be open.");
        }
    }

    public override Task<int> SaveChangesAsync(bool acceptAllChangesOnSuccess, CancellationToken cancellationToken = default)
    {
        ChangeTracker.DetectChanges();
        var changed = ChangeTracker.Entries()
            .Where(e => e.State is EntityState.Added or EntityState.Modified or EntityState.Deleted).ToList();
        if (changed.Count > 0 && !changed.Any(e => e.Entity is AuditEvent))
        {
            throw new InvalidOperationException("Every change needs an audit event in the same save.");
        }
        foreach (var entry in changed.Where(e => e.State == EntityState.Modified))
        {
            if (entry.Entity is IVersioned versioned)
            {
                versioned.RowVersion++;
            }
        }
        PolicyChanged |= changed.Any(e => e.Entity is IPolicyInput);
        return base.SaveChangesAsync(acceptAllChangesOnSuccess, cancellationToken);
    }

    protected override void ConfigureConventions(ModelConfigurationBuilder configurationBuilder)
    {
        configurationBuilder.Properties<Status>().HaveConversion<SnakeCaseEnumConverter<Status>>();
        configurationBuilder.Properties<Scope>().HaveConversion<SnakeCaseEnumConverter<Scope>>();
        configurationBuilder.Properties<TenantRole>().HaveConversion<SnakeCaseEnumConverter<TenantRole>>();
    }

    protected override void OnModelCreating(ModelBuilder modelBuilder)
    {
        modelBuilder.Entity<Tenant>(e =>
        {
            e.ToTable("tenants", t => t.HasCheckConstraint("ck_tenants_status", "status IN ('active', 'disabled')"));
            e.HasIndex(x => x.Name).IsUnique();
        });
        modelBuilder.Entity<Membership>(e =>
        {
            e.ToTable("memberships", t => t.HasCheckConstraint("ck_memberships_role", "role IN ('tenant_viewer', 'tenant_admin')"));
            e.HasIndex(x => new { x.TenantId, x.Issuer, x.Subject }).IsUnique();
            e.HasOne<Tenant>().WithMany().HasForeignKey(x => x.TenantId).OnDelete(DeleteBehavior.Restrict);
            e.HasQueryFilter(x => x.TenantId == tenantId);
        });
        modelBuilder.Entity<Project>(e =>
        {
            e.ToTable("projects", t => t.HasCheckConstraint("ck_projects_status", "status IN ('active', 'disabled')"));
            e.HasAlternateKey(x => new { x.TenantId, x.Id });
            e.HasIndex(x => new { x.TenantId, x.Name }).IsUnique();
            e.HasOne<Tenant>().WithMany().HasForeignKey(x => x.TenantId).OnDelete(DeleteBehavior.Restrict);
            e.HasQueryFilter(x => x.TenantId == tenantId);
        });
        modelBuilder.Entity<ApiKey>(e =>
        {
            e.ToTable("api_keys", t => t.HasCheckConstraint("ck_api_keys_hash", "secret_sha256 ~ '^[0-9a-f]{64}$'"));
            e.HasAlternateKey(x => new { x.TenantId, x.ProjectId, x.Id });
            // A revoked or rotated key gives up its name.
            e.HasIndex(x => new { x.ProjectId, x.Name }).IsUnique().HasFilter("revoked_at IS NULL AND rotated_at IS NULL");
            e.HasIndex(x => x.RotatedFrom).IsUnique();
            // The tenant is part of the key, so a row cannot point into another tenant.
            e.HasOne<Project>().WithMany().HasForeignKey(x => new { x.TenantId, x.ProjectId })
                .HasPrincipalKey(x => new { x.TenantId, x.Id }).OnDelete(DeleteBehavior.Restrict);
            e.HasOne<ApiKey>().WithMany().HasForeignKey(x => new { x.TenantId, x.ProjectId, x.RotatedFrom })
                .HasPrincipalKey(x => new { x.TenantId, x.ProjectId, x.Id }).OnDelete(DeleteBehavior.Restrict);
            e.HasQueryFilter(x => x.TenantId == tenantId);
        });
        modelBuilder.Entity<Limit>(e =>
        {
            e.ToTable("limits", t =>
            {
                t.HasCheckConstraint("ck_limits_scope_type", "scope_type IN ('tenant', 'project', 'key')");
                t.HasCheckConstraint("ck_limits_own_tenant", "scope_type <> 'tenant' OR scope_id = tenant_id");
            });
            e.HasKey(x => new { x.ScopeType, x.ScopeId });
            e.HasOne<Tenant>().WithMany().HasForeignKey(x => x.TenantId).OnDelete(DeleteBehavior.Restrict);
            e.HasQueryFilter(x => x.TenantId == tenantId);
        });
        modelBuilder.Entity<OutboxMessage>(e =>
        {
            e.ToTable("outbox", t => t.HasCheckConstraint("ck_outbox_topic", $"topic IN ('{OutboxMessage.Revoked}', '{OutboxMessage.Restored}')"));
            e.Property(x => x.Id).UseIdentityAlwaysColumn();
            e.Property(x => x.Payload).HasColumnType("jsonb");
            // The relay asks twice a second, and almost every row is already sent.
            e.HasIndex(x => x.Id).HasDatabaseName("IX_outbox_unsent").HasFilter("sent_at IS NULL");
        });
        modelBuilder.Entity<AuditEvent>(e =>
        {
            e.ToTable("audit_events");
            e.Property(x => x.Changes).HasColumnType("jsonb");
            e.HasIndex(x => new { x.TenantId, x.Id });
            e.HasOne<Tenant>().WithMany().HasForeignKey(x => x.TenantId).OnDelete(DeleteBehavior.Restrict);
            e.HasQueryFilter(x => x.TenantId == tenantId);
        });

        modelBuilder.Entity<RoutingDraft>(e =>
        {
            e.ToTable("routing_draft", t => t.HasCheckConstraint("ck_routing_draft_one_row", $"id = '{RoutingDraft.OnlyId}'"));
            e.Property(x => x.Content).HasColumnType("jsonb");
        });
        modelBuilder.Entity<PolicyVersion>(e =>
        {
            e.ToTable("policy_versions");
            e.HasKey(x => x.Version);
            e.Property(x => x.Version).ValueGeneratedNever();
            e.Property(x => x.Content).HasColumnType("jsonb");
            e.HasOne<PolicyVersion>().WithMany().HasForeignKey(x => x.RolledBackFrom).OnDelete(DeleteBehavior.Restrict);
        });
        modelBuilder.Entity<PolicyCounter>(e =>
        {
            e.ToTable("policy_counter", t => t.HasCheckConstraint("ck_policy_counter_one_row", $"id = {PolicyCounter.OnlyId}"));
            e.Property(x => x.Id).ValueGeneratedNever();
        });

        foreach (var entity in modelBuilder.Model.GetEntityTypes())
        {
            foreach (var property in entity.GetProperties())
            {
                property.SetColumnName(SnakeCase.From(property.Name));
                if (property.Name == nameof(IVersioned.RowVersion))
                {
                    property.IsConcurrencyToken = true;
                }
            }
        }
    }
}
