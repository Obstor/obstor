import { SelectMenu } from "../SelectMenu";
import { type PanelProps, SettingRow } from "./shared";

const NAMES: Record<string, string> = { off: "off", s2: "S2", zstd: "Zstandard" };
const DEDUP = "dedup";

export function CompressionPanel({
  config,
  onChange,
  reason,
  serverDefault,
}: PanelProps & { serverDefault: string }) {
  return (
    <div className="space-y-3">
      <SettingRow
        label="Compress or deduplicate new objects"
        description={`Server default: ${NAMES[serverDefault] ?? serverDefault}. Uploads that do not shrink are stored as sent. Stored objects are not changed.`}
        note={reason}
      >
        <fieldset disabled={reason !== null} className="min-w-0 disabled:opacity-50">
          <SelectMenu
            value={config.compression}
            onChange={(compression: string) => onChange({ compression })}
            label="Compression"
            options={[
              { value: "", label: "Server default" },
              { value: "off", label: "Off" },
              { value: "s2", label: "S2 (faster)" },
              { value: "zstd", label: "Zstandard (smaller)" },
              { value: DEDUP, label: "Deduplicate" },
            ]}
            className="w-48"
          />
        </fieldset>
      </SettingRow>
      {config.compression === DEDUP && (
        <p className="text-[13px] leading-relaxed text-stone-400">
          Uploads are split into chunks and each distinct chunk is stored once for this bucket, so a
          repeated backup costs only what changed. Chunks are compressed with Zstandard and are not
          covered by server-side encryption. Space from deleted objects is freed about 3 days later.
        </p>
      )}
    </div>
  );
}
