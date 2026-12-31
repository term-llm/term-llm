import { rebaseHubAssetURL } from '../app/config';
import { useStore } from '../app/context';
import { gallerySource, openMediaGallery } from './transcript-media';

export function GalleryImage({
  url,
  name,
  class: className = 'message-image-button',
  markable,
  width,
  height,
}: {
  url: string;
  name: string;
  class?: string;
  markable?: boolean;
  width?: number;
  height?: number;
}) {
  const store = useStore();
  const src = rebaseHubAssetURL(store.config, url);
  return (
    <button
      class={className}
      type="button"
      ref={(node) => gallerySource(node, src, 'image', name, markable)}
      onClick={() => openMediaGallery(store, src, 'image')}
    >
      <img src={src} alt={name} width={width} height={height} loading="lazy" />
    </button>
  );
}

export interface GalleryImagesProps {
  images: string[];
  name: string;
  markable?: boolean;
}

export function GalleryImages({ images, name, markable }: GalleryImagesProps) {
  return (
    <div class="tool-legacy-images">
      {images.map((url, index) => (
        <GalleryImage key={index} url={url} name={name} markable={markable} />
      ))}
    </div>
  );
}
