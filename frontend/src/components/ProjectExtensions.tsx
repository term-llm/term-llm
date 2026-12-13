import { useLayoutEffect, useRef } from 'preact/hooks';
import { useStore } from '../app/context';
import { extensionRuntime } from '../stores/extension-runtime';
import type { ProjectMount } from '../stores/extension-projects';

export function ProjectExtensions({ projectId }: { projectId: string }) {
  const mounts = useStore().extensionProjects.value?.mounts.value;
  if (!mounts?.length || extensionRuntime.safeMode.value) return null;
  // A script may register before its activation fails or times out.
  const loaded = extensionRuntime.loaded.value;
  return mounts.map((mount) =>
    loaded.includes(mount.extension) ? (
      <ProjectSlot key={mount.key} mount={mount} projectId={projectId} />
    ) : null,
  );
}

function ProjectSlot({ mount, projectId }: { mount: ProjectMount; projectId: string }) {
  const ref = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => mount.render({ element: ref.current!, projectId }), [mount, projectId]);
  return <div ref={ref} data-extension-slot={mount.extension} />;
}
