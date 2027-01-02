import type { IconName } from '../components/Icon';
import { attachmentExtension } from './attachments';

interface FileFormat {
  icon: IconName;
  mimes: string[];
  extensions: string[];
}

const FORMATS: FileFormat[] = [
  {
    icon: 'file-table',
    mimes: [
      'text/csv',
      'text/tab-separated-values',
      'application/csv',
      'application/vnd.ms-excel',
      'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet',
      'application/vnd.oasis.opendocument.spreadsheet',
      'application/vnd.apple.numbers',
    ],
    extensions: ['.csv', '.tsv', '.xls', '.xlsx', '.ods'],
  },
  {
    icon: 'file-archive',
    mimes: [
      'application/zip',
      'application/x-zip-compressed',
      'application/x-tar',
      'application/gzip',
      'application/x-gzip',
      'application/x-7z-compressed',
      'application/x-rar-compressed',
      'application/vnd.rar',
      'application/x-bzip2',
      'application/x-compressed-tar',
    ],
    extensions: ['.zip', '.tar', '.gz', '.tgz', '.7z', '.rar', '.bz2', '.xz'],
  },
  {
    icon: 'file-code',
    mimes: [
      'application/json',
      'application/ld+json',
      'application/xml',
      'application/javascript',
      'application/ecmascript',
      'application/x-javascript',
      'application/typescript',
      'application/x-sh',
      'application/x-shellscript',
      'application/x-yaml',
      'application/yaml',
      'application/toml',
      'application/sql',
      'application/x-sql',
      'application/x-python',
      'application/x-ruby',
      'application/x-httpd-php',
      'application/x-perl',
      'application/x-lua',
      'text/javascript',
      'text/ecmascript',
      'text/typescript',
      'text/css',
      'text/html',
      'text/xml',
      'text/yaml',
      'text/x-yaml',
      'text/x-toml',
      'text/x-sql',
      'text/x-sh',
      'text/x-shellscript',
      'text/x-ruby',
      'text/x-python',
      'text/x-go',
      'text/x-rust',
      'text/x-java',
      'text/x-java-source',
      'text/x-c',
      'text/x-c++',
      'text/x-csrc',
      'text/x-chdr',
      'text/x-c++src',
      'text/x-csharp',
      'text/x-kotlin',
      'text/x-swift',
      'text/x-php',
      'text/x-perl',
      'text/x-lua',
    ],
    extensions: [
      '.rb',
      '.go',
      '.ts',
      '.tsx',
      '.js',
      '.jsx',
      '.py',
      '.rs',
      '.blood',
      '.java',
      '.c',
      '.h',
      '.cpp',
      '.sh',
      '.sql',
      '.json',
      '.yml',
      '.yaml',
      '.toml',
      '.css',
      '.html',
      '.xml',
      '.php',
      '.cs',
      '.kt',
      '.swift',
      '.vue',
      '.svelte',
      '.scss',
      '.lua',
      '.ini',
      '.env',
    ],
  },
  {
    icon: 'file-text',
    mimes: [
      'application/pdf',
      'application/rtf',
      'application/msword',
      'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
      'application/vnd.oasis.opendocument.text',
    ],
    extensions: [
      '.txt',
      '.md',
      '.markdown',
      '.rtf',
      '.pdf',
      '.doc',
      '.docx',
      '.odt',
      '.log',
      '.ppt',
      '.pptx',
    ],
  },
  {
    icon: 'image',
    mimes: [],
    extensions: ['.png', '.jpg', '.jpeg', '.gif', '.webp', '.heic', '.svg'],
  },
  { icon: 'file-audio', mimes: [], extensions: ['.mp3', '.wav', '.m4a', '.ogg', '.flac', '.aac'] },
  { icon: 'file-video', mimes: [], extensions: ['.mp4', '.mov', '.webm', '.mkv', '.avi', '.m4v'] },
];

const MIME_ICONS = new Map(
  FORMATS.flatMap(({ icon, mimes }) => mimes.map((mime) => [mime, icon] as const)),
);
const EXTENSION_ICONS = new Map(
  FORMATS.flatMap(({ icon, extensions }) => extensions.map((name) => [name, icon] as const)),
);
const FAMILY_ICONS = new Map<string, IconName>([
  ['text', 'file-text'],
  ['image', 'image'],
  ['audio', 'file-audio'],
  ['video', 'file-video'],
]);

export function attachmentIconName(mime: string, name: string): IconName {
  const type = (mime || '').toLowerCase().split(';')[0].trim();
  return (
    MIME_ICONS.get(type) ||
    FAMILY_ICONS.get(type.split('/')[0]) ||
    EXTENSION_ICONS.get(attachmentExtension(name)) ||
    'file'
  );
}
