import { MAX_COPIES } from "@/lib/bucket-config";
import { SelectMenu } from "../SelectMenu";
import { type PanelProps, SettingRow } from "./shared";

type Mode = "" | "off" | "regions" | "nodes";

const describe = (policy: string) => {
  const [kind, n] = policy.split(":");
  if (kind === "regions") return `one copy in each of ${n} regions`;
  if (kind === "nodes") return `${n} copies on different nodes in one region`;
  return "no replication (erasure coded across the drive set)";
};

export function ReplicationPanel({
  config,
  onChange,
  reason,
  clusterDefault,
  regions,
}: PanelProps & { clusterDefault: string; regions: number }) {
  const [mode, count = ""] = config.replication.split(":") as [Mode, string?];
  const counted = mode === "regions" || mode === "nodes";
  const tooWide = mode === "regions" && Number(count) > regions;

  return (
    <div className="space-y-3">
      <SettingRow
        label="Copies of each object"
        description={`Cluster default: ${describe(clusterDefault)}.`}
        note={reason}
      >
        <fieldset disabled={reason !== null} className="flex min-w-0 gap-2 disabled:opacity-50">
          <SelectMenu
            value={mode}
            onChange={(m: Mode) =>
              onChange({ replication: m === "regions" || m === "nodes" ? `${m}:2` : m })
            }
            label="Replication mode"
            options={[
              { value: "", label: "Cluster default" },
              { value: "off", label: "Off" },
              { value: "regions", label: "Regions" },
              { value: "nodes", label: "Nodes in one region" },
            ]}
            className="w-48"
          />
          {counted && (
            <input
              type="number"
              min="1"
              max={MAX_COPIES}
              step="1"
              inputMode="numeric"
              value={count}
              onChange={(e) => onChange({ replication: `${mode}:${e.target.value}` })}
              aria-label={mode === "regions" ? "Number of regions" : "Number of nodes"}
              className="bg-surface font-body h-9 w-20 rounded-lg border border-stone-800 px-3 text-base text-stone-100 transition-colors outline-none focus:border-amber-500 disabled:opacity-50 sm:text-sm"
            />
          )}
        </fieldset>
      </SettingRow>
      {config.replication !== "" && (
        <p className="text-[13px] leading-relaxed text-stone-400">
          This bucket keeps {describe(config.replication)}. Existing objects move in the background
          after saving.
        </p>
      )}
      {tooWide && (
        <p className="text-[13px] leading-relaxed text-amber-400">
          This cluster has {regions} {regions === 1 ? "region" : "regions"}. Extra copies go to
          other nodes until more regions join.
        </p>
      )}
    </div>
  );
}
