import { useId, useRef } from 'preact/hooks';
import { Carousel } from './Carousel';
import { GalleryImage, type GalleryImagesProps } from './GalleryImages';

export function ViewedImageCarousel({ images, name }: GalleryImagesProps) {
  const strip = useRef<HTMLUListElement>(null);
  return (
    <Carousel strip={strip} id={useId()} label="Images" count={images.length}>
      {images.map((url, index) => (
        <li class="attachment-chip is-image" key={index}>
          <GalleryImage class="att-preview" url={url} name={name} />
        </li>
      ))}
    </Carousel>
  );
}
