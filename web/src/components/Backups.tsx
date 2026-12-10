import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { DatabaseBackup } from "lucide-react";
import { api } from "@/lib/api";
import { formatDateTime, formatInterval, timeAgo } from "@/lib/utils";
import { toast } from "@/components/ui/toast";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { ErrorNote } from "@/components/Layout";
import { useCanEdit } from "@/components/AuthGate";

/** Settings → Backups: the database snapshots kept on the agent's volume. */
export function BackupsCard() {
  const backups = useQuery({ queryKey: ["backups"], queryFn: api.backups, refetchInterval: 60_000 });
  const canEdit = useCanEdit();
  const qc = useQueryClient();
  const take = useMutation({
    mutationFn: api.takeSnapshot,
    onSuccess: () => {
      toast.success("Snapshot taken");
      qc.invalidateQueries({ queryKey: ["backups"] });
    },
    onSettled: () => qc.invalidateQueries({ queryKey: ["backups"] }),
  });
  const b = backups.data;

  return (
    <Card section id="backups">
      <CardHeader className="flex-row flex-wrap items-start justify-between gap-4">
        <div>
          <CardTitle className="flex items-center gap-2">
            <DatabaseBackup className="size-4" /> Backups
          </CardTitle>
          <CardDescription>
            {b?.enabled
              ? `A snapshot of the database every ${formatInterval(b.every_seconds ?? 0)}, keeping the newest ${b.keep}, in the snapshots folder next to it${b.upload_to ? `, each uploaded to ${b.upload_to}` : ""}.`
              : "Snapshots of the database: monitors, history, channels and users."}
          </CardDescription>
        </div>
        {b?.enabled && canEdit && (
          <Button variant="outline" size="sm" onClick={() => take.mutate()} disabled={take.isPending}>
            {take.isPending ? "Taking a snapshot…" : "Take a snapshot now"}
          </Button>
        )}
      </CardHeader>
      <CardContent>
        {/* A failed snapshot shows as the status's error below. Anything else
            the button ran into shows until the status is read again after it. */}
        <ErrorNote
          error={backups.error ?? (b?.error || backups.dataUpdatedAt > take.submittedAt ? null : take.error)}
        />
        {b && !b.enabled && (
          <p className="text-sm text-muted-foreground">
            Off. Set <code className="font-mono text-xs">SNAPSHOT_EVERY</code> (for example 6h), or an S3 bucket to
            upload them to, to turn them on.
          </p>
        )}
        {b?.enabled && (
          <div className="flex flex-col gap-3">
            {b.error && b.error_at && (
              <p role="alert" className="text-sm text-down">
                The last attempt failed {timeAgo(b.error_at)}: {b.error}
              </p>
            )}
            {b.snapshots.length === 0 ? (
              <p className="text-sm text-muted-foreground">No snapshot yet.</p>
            ) : (
              <ul className="-my-2 divide-y text-sm">
                {b.snapshots.map((s) => (
                  <li key={s.file} className="flex flex-wrap items-baseline gap-x-4 gap-y-0.5 py-2">
                    <span className="w-24 shrink-0" data-tip={formatDateTime(s.at)}>
                      {timeAgo(s.at)}
                    </span>
                    <span className="min-w-0 flex-1 truncate font-mono text-xs text-muted-foreground">{s.file}</span>
                    <span className="flex gap-3 text-muted-foreground">
                      {b.upload_to && (
                        <span className={s.uploaded ? undefined : "text-paused"}>
                          {s.uploaded ? "Uploaded" : "Not uploaded"}
                        </span>
                      )}
                      <span className="tabular-nums">{formatSize(s.size)}</span>
                    </span>
                  </li>
                ))}
              </ul>
            )}
          </div>
        )}
      </CardContent>
    </Card>
  );
}

function formatSize(bytes: number) {
  if (bytes < 1024 * 1024) return `${Math.max(1, Math.round(bytes / 1024))} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}
