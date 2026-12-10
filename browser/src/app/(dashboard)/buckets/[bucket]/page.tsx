import { notFound } from "next/navigation";
import type { ReactNode } from "react";
import { ActivityView } from "@/components/ActivityView";
import { BucketView } from "@/components/BucketView";
import { BucketAccess } from "@/components/bucket-settings/BucketAccess";
import { BucketSettings } from "@/components/bucket-settings/BucketSettings";
import { getBucketAccessAction, getBucketConfigAction, listActivityAction } from "@/lib/actions";
import { parseTab } from "@/lib/bucket-tabs";
import { formatDay } from "@/lib/format";
import type { Entry } from "@/lib/objects";
import {
  bucketAccess,
  listBuckets,
  publicURL,
  RPCError,
  rpc,
  rpcSettled,
  serverInfo,
} from "@/lib/rpc";

interface RawObject {
  name: string;
  size: number;
  lastModified: string;
  etag?: string;
}

function missingBucket(code: string | undefined): boolean {
  return code === "NoSuchBucket" || code === "InvalidBucketName";
}

export default async function BucketPage({
  params,
  searchParams,
}: {
  params: Promise<{ bucket: string }>;
  searchParams: Promise<{ prefix?: string | string[]; tab?: string | string[] }>;
}) {
  const { bucket } = await params;
  const sp = await searchParams;
  const prefix = typeof sp.prefix === "string" ? sp.prefix : "";
  const tab = parseTab(sp.tab);
  const [all] = await rpcSettled([listBuckets()]);
  const buckets = all.status === "fulfilled" ? all.value : [];
  const current = buckets.find((b) => b.name === bucket);

  // ListBuckets checks the root prefix, scoped buckets only reachable at this prefix.
  const [[list, access], info, settingsLoad, accessLoad, activityLoad] = await Promise.all([
    rpcSettled([
      tab === "objects" || !current
        ? rpc<{ objects: RawObject[] | null }>("ListObjects", {
            bucketName: bucket,
            prefix: tab === "activity" ? "" : prefix,
            marker: "",
          })
        : null,
      bucketAccess([bucket]),
    ]),
    serverInfo(),
    tab === "settings" ? getBucketConfigAction(bucket) : null,
    tab === "access" ? getBucketAccessAction(bucket) : null,
    tab === "activity" ? listActivityAction({ bucket }) : null,
  ]);

  if (
    list.status === "rejected" &&
    list.reason instanceof RPCError &&
    missingBucket(list.reason.code)
  ) {
    notFound();
  }

  const configLoad = settingsLoad ?? accessLoad;
  if (configLoad && "error" in configLoad && missingBucket(configLoad.code)) notFound();

  const entries: Entry[] =
    tab === "objects" && list.status === "fulfilled" && list.value
      ? (list.value.objects ?? []).map((o) => ({
          name: o.name,
          size: o.size,
          modified: o.lastModified,
          etag: o.etag ?? "",
        }))
      : [];
  // Bucket key remounts with that bucket data
  let body: ReactNode = null;
  if (settingsLoad) body = <BucketSettings key={bucket} bucket={bucket} load={settingsLoad} />;
  if (accessLoad) body = <BucketAccess key={bucket} bucket={bucket} load={accessLoad} />;
  if (activityLoad)
    body = (
      <ActivityView
        key={bucket}
        initial={activityLoad}
        filters={{ bucket, accessKey: "", group: "" }}
        buckets={[]}
        scope="bucket"
      />
    );

  return (
    <BucketView
      bucket={bucket}
      prefix={prefix}
      tab={tab}
      entries={entries}
      error={
        tab === "objects" && list.status === "rejected"
          ? list.reason instanceof Error
            ? list.reason.message
            : "Failed to load objects"
          : ""
      }
      created={current?.creationDate ? formatDay(current.creationDate) : ""}
      access={access.status === "fulfilled" ? (access.value[bucket] ?? null) : null}
      url={`${publicURL()}/${bucket}`}
      buckets={buckets.map((b) => b.name)}
      showLocations={info?.canSeeFleet ?? false}
    >
      {body}
    </BucketView>
  );
}
