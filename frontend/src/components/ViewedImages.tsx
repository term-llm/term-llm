import { GalleryImages, type GalleryImagesProps } from './GalleryImages';
import { lazyComponent } from './lazyComponent';

const Thumbnails = lazyComponent<GalleryImagesProps>(
  () =>
    import('./ViewedImageCarousel')
      .then((module) => module.ViewedImageCarousel)
      .catch(() => GalleryImages),
  <div class="tool-viewed-images-pending" />,
);

export function ViewedImages({ images }: { images: string[] }) {
  if (!images.length) return null;
  const Images = images.length === 1 ? GalleryImages : Thumbnails;
  return (
    <div class="tool-viewed-images">
      <Images images={images} name="view_image output" />
    </div>
  );
}
