import { Dialog, DialogContent, DialogTitle } from "@/components/ui/dialog";
import {
  ChevronLeft,
  ChevronRight,
  Download,
  Eye,
  File,
  Image as ImageIcon,
  Loader2,
  MapPin,
  Music,
  Phone,
  UserRound,
  Play,
  Video,
  X,
  ZoomIn,
  ZoomOut,
} from "lucide-react";
import { lazy, Suspense, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { AnnotationEditorType, AnnotationMode, getDocument, GlobalWorkerOptions } from "pdfjs-dist";
import type { PDFViewer } from "pdfjs-dist/web/pdf_viewer.mjs";
import pdfWorkerUrl from "pdfjs-dist/build/pdf.worker.min.mjs?url";

import { GetAttachmentData, GetProviderAttachmentData, OpenFile, SaveAttachmentDimensions, SaveAttachmentToFile } from "../../wailsjs/go/main/App";
import { BrowserOpenURL } from "../lib/browser";
import { VoiceMessage } from "./VoiceMessage";
import { MessageActions } from "./MessageActions";
import type { MessageHandlers } from "./MessageBubbleItem";
import { getMessageDomId } from "@/lib/messageUtils";
import { sameUserId } from "@/lib/userIdentity";
import { models } from "../../wailsjs/go/models";
import { MessageReactions } from "./MessageReactions";
import { isStructuredAdaptiveCardAttachment, StructuredAdaptiveCard } from "./StructuredAdaptiveCard";
import { StructuredEventCard } from "./StructuredEventCard";
import { isStructuredEventCardAttachment } from "../lib/structuredEventCard";

import { dataUrlToBlob, dataUrlToBytes } from "@/lib/attachmentData";
import { getOfficeFormat } from "@/lib/officeDocument";

const DocumentPreview = lazy(() => import("./DocumentPreview"));
const TextDocumentPreview = lazy(() => import("./TextDocumentPreview"));

GlobalWorkerOptions.workerSrc = pdfWorkerUrl;

// Module-level cache for small previews. It is deliberately byte-bounded: data
// URLs are substantially larger than their source files and otherwise survive
// for the entire WebView lifetime.
const _attachmentDataCache = new Map<string, string>();
const _attachmentFailedUrls = new Set<string>();
const _attachmentLoadingUrls = new Set<string>();
const MAX_ATTACHMENT_CACHE_BYTES = 32 * 1024 * 1024;
let attachmentCacheBytes = 0;

function getCachedAttachment(url: string): string | undefined {
  const data = _attachmentDataCache.get(url);
  if (data !== undefined) {
    // Map insertion order gives us a compact LRU implementation.
    _attachmentDataCache.delete(url);
    _attachmentDataCache.set(url, data);
  }
  return data;
}

function cacheAttachment(url: string, data: string): void {
  const previous = _attachmentDataCache.get(url);
  if (previous) attachmentCacheBytes -= previous.length * 2;
  _attachmentDataCache.delete(url);

  const bytes = data.length * 2;
  // Never retain a full-resolution file larger than the whole preview cache.
  if (bytes > MAX_ATTACHMENT_CACHE_BYTES) return;
  _attachmentDataCache.set(url, data);
  attachmentCacheBytes += bytes;

  while (attachmentCacheBytes > MAX_ATTACHMENT_CACHE_BYTES) {
    const oldest = _attachmentDataCache.entries().next().value as [string, string] | undefined;
    if (!oldest) break;
    _attachmentDataCache.delete(oldest[0]);
    attachmentCacheBytes -= oldest[1].length * 2;
  }
}

async function copyImageToClipboard(source: string): Promise<void> {
  const png = (async () => {
    const image = new Image();
    image.src = source;
    await image.decode();

    const canvas = document.createElement("canvas");
    canvas.width = image.naturalWidth;
    canvas.height = image.naturalHeight;
    canvas.getContext("2d")!.drawImage(image, 0, 0);
    return new Promise<Blob>((resolve, reject) =>
      canvas.toBlob((value) => value ? resolve(value) : reject(new Error("Image conversion failed")), "image/png"),
    );
  })();
  await navigator.clipboard.write([new ClipboardItem({ "image/png": png })]);
}

// Drop base64 strings before an extended background/sleep period. WebKit can
// retain decoded image surfaces after JS has released the corresponding string.
export function clearAttachmentCache(): void {
  _attachmentDataCache.clear();
  _attachmentLoadingUrls.clear();
  _attachmentFailedUrls.clear();
  attachmentCacheBytes = 0;
}

interface Attachment {
  type: string;
  url: string;
  fileName: string;
  fileSize: number;
  mimeType: string;
  thumbnail?: string;
  width?: number;
  height?: number;
  latitude?: number;
  longitude?: number;
  locationName?: string;
  address?: string;
  isLive?: boolean;
  accuracy?: number;
  locationUpdatedAt?: string;
  expiresAt?: string;
  contactName?: string;
  contactPhones?: string[];
  cardJson?: string;
  transcription?: string;
}

function openStreetMapEmbedURL(latitude: number, longitude: number): string {
  const delta = 0.008;
  const bbox = [longitude - delta, latitude - delta, longitude + delta, latitude + delta]
    .map((coordinate) => coordinate.toFixed(7))
    .join(",");
  return `https://www.openstreetmap.org/export/embed.html?bbox=${encodeURIComponent(bbox)}&layer=mapnik&marker=${latitude.toFixed(7)}%2C${longitude.toFixed(7)}`;
}

interface MessageAttachmentsProps {
  attachments: string; // JSON string from message.attachments
  conversationID: string;
  messageID: string;
  isFromMe: boolean;
  layout?: "bubble" | "irc";
  showToast?: (message: string, type?: "error" | "success" | "info", action?: { label: string; onClick: () => void }) => void;
  galleryMessages?: models.Message[];
  messageHandlers?: MessageHandlers;
  providerInstanceId?: string;
  protocol?: string;
  currentUserId?: string;
  participantNames?: Map<string, string>;
  allMessages?: models.Message[];
  isGroupConversation?: boolean;
}

// Layout corrections (notably when appending an optimistic message) can make
// IntersectionObserver report a visible attachment as off-screen for a frame.
// Keep decoded media through that transient state, while still releasing it
// when the user genuinely scrolls it away.
const OFFSCREEN_MEDIA_RELEASE_DELAY_MS = 1500;

function formatFileSize(bytes: number): string {
  if (bytes < 1024) return bytes + " B";
  if (bytes < 1024 * 1024) return (bytes / 1024).toFixed(1) + " KB";
  return (bytes / (1024 * 1024)).toFixed(1) + " MB";
}

type FileKind = "pdf" | "presentation" | "document" | "spreadsheet" | "other";

function isTextPreview(fileName: string, mimeType: string): boolean {
  const extension = getFileExtension(fileName).toLowerCase();
  const mime = mimeType?.split(";")[0].trim().toLowerCase();
  return ["eml", "vcf", "vcard"].includes(extension) || ["message/rfc822", "text/vcard", "text/x-vcard"].includes(mime);
}

function getTextPreviewKind(fileName: string, mimeType: string): "eml" | "vcard" {
  const extension = getFileExtension(fileName).toLowerCase();
  return extension === "eml" || mimeType?.toLowerCase().startsWith("message/rfc822") ? "eml" : "vcard";
}

type FileBadgeIconProps = React.SVGProps<SVGSVGElement> & {
  accent: string;
  label: string;
  labelSize?: number;
};

function FileBadgeIcon({ accent, label, labelSize = 13, ...props }: FileBadgeIconProps) {
  return (
    <svg viewBox="0 0 32 32" fill="none" aria-hidden="true" {...props}>
      <path d="M7 2.75h11.5L25 9.3v19.95H7z" fill="white" fillOpacity=".96" stroke={accent} strokeWidth="1.5" />
      <path d="M18.5 2.75V9.3H25" fill={accent} fillOpacity=".2" stroke={accent} strokeWidth="1.5" strokeLinejoin="round" />
      <rect x="2" y="10" width="22" height="17" rx="2.5" fill={accent} />
      <text
        x="13"
        y="22.2"
        fill="white"
        fontFamily="Inter, Arial, sans-serif"
        fontSize={labelSize}
        fontWeight="700"
        textAnchor="middle"
      >
        {label}
      </text>
    </svg>
  );
}

const PdfFileIcon = (props: React.SVGProps<SVGSVGElement>) => <FileBadgeIcon {...props} accent="#e53935" label="PDF" labelSize={7.5} />;
const PowerPointFileIcon = (props: React.SVGProps<SVGSVGElement>) => <FileBadgeIcon {...props} accent="#d24726" label="P" />;
const WordFileIcon = (props: React.SVGProps<SVGSVGElement>) => <FileBadgeIcon {...props} accent="#185abd" label="W" />;
const ExcelFileIcon = (props: React.SVGProps<SVGSVGElement>) => <FileBadgeIcon {...props} accent="#107c41" label="X" />;

function getFileKind(fileName: string, mimeType: string): FileKind {
  const extension = getFileExtension(fileName).toLowerCase();

  if (extension === "pdf" || mimeType === "application/pdf") return "pdf";
  if (["ppt", "pptx", "odp"].includes(extension) || mimeType.includes("presentation") || mimeType.includes("powerpoint")) return "presentation";
  if (["doc", "docx", "odt", "rtf"].includes(extension) || mimeType.includes("wordprocessing") || mimeType.includes("msword")) return "document";
  if (["xls", "xlsx", "ods", "csv"].includes(extension) || mimeType.includes("excel") || mimeType.includes("spreadsheet")) return "spreadsheet";
  return "other";
}

function getFileIcon(fileName: string, mimeType: string, type: string) {
  if (type === "image" || mimeType.startsWith("image/")) {
    return ImageIcon;
  }
  if (type === "video" || mimeType.startsWith("video/")) {
    return Video;
  }
  if (type === "audio" || mimeType.startsWith("audio/")) {
    return Music;
  }
  const fileKind = getFileKind(fileName, mimeType);
  if (fileKind === "pdf") return PdfFileIcon;
  if (fileKind === "presentation") return PowerPointFileIcon;
  if (fileKind === "document") return WordFileIcon;
  if (fileKind === "spreadsheet") return ExcelFileIcon;
  return File;
}

function getFileExtension(fileName: string): string {
  const parts = fileName.split(".");
  return parts.length > 1 ? parts[parts.length - 1].toUpperCase() : "";
}

function PdfPreview({
  dataUrl,
  onReady,
  onError,
}: {
  dataUrl: string;
  onReady: () => void;
  onError: (error: unknown) => void;
}) {
  const { t } = useTranslation();
  const containerRef = useRef<HTMLDivElement>(null);
  const viewerRef = useRef<PDFViewer | null>(null);
  const [pageNumber, setPageNumber] = useState(1);
  const [pageCount, setPageCount] = useState(0);

  useEffect(() => {
    const container = containerRef.current!;
    const controller = new AbortController();
    const { signal } = controller;
    const loadingTask = getDocument({ data: dataUrlToBytes(dataUrl) });
    let style: HTMLStyleElement | undefined;
    Promise.all([loadingTask.promise, import("pdfjs-dist/web/pdf_viewer.mjs"), import("pdfjs-dist/web/pdf_viewer.css?inline")])
      .then(([pdf, { PDFViewer, EventBus }, css]) => {
        if (signal.aborted) return;
        style = document.createElement("style");
        // Keep PDF.js's root color scheme and layout variables inside the preview.
        style.textContent = css.default.replaceAll(":root", ".loom-pdf-preview");
        container.appendChild(style);
        const eventBus = new EventBus();
        const options = {
          container, eventBus, abortSignal: signal,
          annotationMode: AnnotationMode.DISABLE,
          annotationEditorMode: AnnotationEditorType.DISABLE,
        };
        const viewer = new PDFViewer(options);
        viewerRef.current = viewer;
        eventBus.on("pagesinit", () => { viewer.currentScaleValue = "page-width"; });
        eventBus.on("pagechanging", ({ pageNumber }: { pageNumber: number }) => setPageNumber(pageNumber));
        eventBus.on("pagerendered", ({ error }: { error?: unknown }) => {
          if (!signal.aborted) {
            if (error) onError(error);
            else onReady();
          }
        });
        setPageCount(pdf.numPages);
        viewer.setDocument(pdf);
        return viewer.pagesPromise;
      })
      .catch((error) => { if (!signal.aborted) onError(error); });

    return () => {
      controller.abort();
      // PDF.js accepts null to unload the document, despite its type declaration.
      viewerRef.current?.setDocument(null!);
      viewerRef.current = null;
      style?.remove();
      void loadingTask.destroy();
    };
  }, [dataUrl, onError, onReady]);

  const goToPage = (number: number) => {
    if (viewerRef.current) viewerRef.current.currentPageNumber = number;
  };

  return (
    <div className="flex h-[85vh] flex-col bg-muted/40">
      {pageCount > 1 && (
        <div className="flex h-12 shrink-0 items-center justify-center gap-3 border-b bg-background px-14">
          <button type="button" onClick={() => goToPage(pageNumber - 1)} disabled={pageNumber <= 1} className="rounded p-1 disabled:opacity-40" aria-label={t("previous_page")}>
            <ChevronLeft className="h-5 w-5" />
          </button>
          <span className="text-sm">{t("pdf_page", { current: pageNumber, total: pageCount })}</span>
          <button type="button" onClick={() => goToPage(pageNumber + 1)} disabled={pageNumber >= pageCount} className="rounded p-1 disabled:opacity-40" aria-label={t("next_page")}>
            <ChevronRight className="h-5 w-5" />
          </button>
        </div>
      )}
      <div className="relative min-h-0 flex-1">
        <div ref={containerRef} className="loom-pdf-preview absolute inset-0 overflow-auto select-text" tabIndex={0}>
          <div className="pdfViewer" />
        </div>
      </div>
    </div>
  );
}

function VisibleImageAttachment({
  attachment,
  messageID,
  providerInstanceId,
  onOpen,
  onDownload,
}: {
  attachment: Attachment;
  messageID: string;
  providerInstanceId?: string;
  onOpen: () => void;
  onDownload: () => void;
}) {
  const elementRef = useRef<HTMLDivElement>(null);
  const [isVisible, setIsVisible] = useState(false);
  const [imageData, setImageData] = useState<string | null>(null);
  const [failed, setFailed] = useState(false);
  const [loadAttempt, setLoadAttempt] = useState(0);
  const [hovered, setHovered] = useState(false);
  const [loadedFromThumbnail, setLoadedFromThumbnail] = useState(false);
  const dimensionsPersistedRef = useRef(Boolean(attachment.width && attachment.height));
  const [dimensions, setDimensions] = useState(() =>
    attachment.width && attachment.height ? { width: attachment.width, height: attachment.height } : null
  );

  const frameStyle = useMemo(() => {
    if (!dimensions) return { width: "320px", height: "200px" };
    // Thumbnail files can be much smaller than their display size. Calculate
    // both dimensions explicitly so a percentage-height child cannot stretch
    // the frame independently of its width.
    const scale = Math.min(640 / dimensions.width, 200 / dimensions.height);
    const displayWidth = Math.max(1, Math.round(dimensions.width * scale));
    const displayHeight = Math.max(1, Math.round(dimensions.height * scale));
    return {
      width: `min(${displayWidth}px, 100%)`,
      height: `${displayHeight}px`,
    };
  }, [dimensions]);

  useEffect(() => {
    const element = elementRef.current;
    if (!element || typeof IntersectionObserver === "undefined") {
      setIsVisible(true);
      return;
    }
    const observer = new IntersectionObserver(([entry]) => setIsVisible(entry.isIntersecting), {
      threshold: 0.01,
    });
    observer.observe(element);
    return () => observer.disconnect();
  }, []);

  useEffect(() => {
    if (!isVisible) {
      const releaseTimer = window.setTimeout(() => {
        setImageData(null);
        setFailed(false);
      }, OFFSCREEN_MEDIA_RELEASE_DELAY_MS);
      return () => window.clearTimeout(releaseTimer);
    }

    let active = true;
    setFailed(false);
    const load = async () => {
      const getData = (source: string) => providerInstanceId
        ? GetProviderAttachmentData(providerInstanceId, source)
        : GetAttachmentData(source);
      let hasPreview = false;
      if (attachment.thumbnail && attachment.thumbnail !== attachment.url) {
        try {
          const thumbnail = await getData(attachment.thumbnail);
          if (!active) return;
          setLoadedFromThumbnail(true);
          setImageData(thumbnail);
          hasPreview = true;
        } catch (error) {
          console.warn("[MessageAttachments] Failed to load image thumbnail:", error);
        }
      }
      try {
        // The thumbnail is only a placeholder. Display the full image once it
        // loads so small provider previews are not enlarged and blurred.
        const data = await getData(attachment.url);
        if (active) {
          setLoadedFromThumbnail(false);
          setImageData(data);
        }
      } catch (error) {
        console.warn("[MessageAttachments] Failed to load image:", error);
        if (active && !hasPreview) setFailed(true);
      }
    };
    void load();
    return () => { active = false; };
  }, [attachment.thumbnail, attachment.url, isVisible, loadAttempt, providerInstanceId]);

  return (
    <div
      ref={elementRef}
      className="message-attachment__image relative cursor-pointer rounded-lg overflow-hidden"
      style={frameStyle}
      onClick={() => imageData && onOpen()}
      onMouseEnter={() => setHovered(true)}
      onMouseLeave={() => setHovered(false)}
    >
      {imageData ? (
        <img
          src={imageData}
          alt={attachment.fileName}
          onLoad={(event) => {
            const width = event.currentTarget.naturalWidth;
            const height = event.currentTarget.naturalHeight;
            if (!width || !height) return;
            setDimensions({ width, height });
            if (!loadedFromThumbnail && !dimensionsPersistedRef.current && messageID) {
              dimensionsPersistedRef.current = true;
              void SaveAttachmentDimensions(messageID, attachment.url, width, height).catch((error) => {
                dimensionsPersistedRef.current = false;
                console.warn("[MessageAttachments] Failed to persist image dimensions:", error);
              });
            }
          }}
          onError={() => {
            setImageData(null);
            setFailed(true);
          }}
          style={{ width: "100%", height: "100%", objectFit: "contain" }}
          className="bg-muted"
        />
      ) : (
        <div className="w-full h-full bg-muted flex flex-col items-center justify-center gap-2">
          <ImageIcon className="h-12 w-12 text-muted-foreground" />
          {failed && (
            <>
              <span className="max-w-[90%] truncate text-xs text-muted-foreground">Impossible de charger l’image</span>
              <button
                type="button"
                className="rounded bg-background/70 px-2 py-1 text-xs text-foreground hover:bg-background"
                onClick={(event) => {
                  event.stopPropagation();
                  setFailed(false);
                  setLoadAttempt((attempt) => attempt + 1);
                }}
              >
                Réessayer
              </button>
            </>
          )}
        </div>
      )}
      {hovered && imageData && (
        <button
          className="absolute bottom-2 right-2 p-1.5 rounded-full bg-black/40 hover:bg-black/60 transition-colors"
          onClick={(event) => { event.stopPropagation(); onDownload(); }}
          title="Télécharger"
        >
          <Download className="h-4 w-4 text-white" />
        </button>
      )}
    </div>
  );
}

function MosaicImageAttachment({
  attachment,
  providerInstanceId,
  onOpen,
  className,
}: {
  attachment: Attachment;
  providerInstanceId?: string;
  onOpen: () => void;
  className?: string;
}) {
  const elementRef = useRef<HTMLButtonElement>(null);
  const [isVisible, setIsVisible] = useState(false);
  const [imageData, setImageData] = useState<string | null>(null);

  useEffect(() => {
    const element = elementRef.current;
    if (!element || typeof IntersectionObserver === "undefined") {
      setIsVisible(true);
      return;
    }
    const observer = new IntersectionObserver(([entry]) => setIsVisible(entry.isIntersecting), {
      threshold: 0.01,
    });
    observer.observe(element);
    return () => observer.disconnect();
  }, []);

  useEffect(() => {
    if (!isVisible) {
      const releaseTimer = window.setTimeout(
        () => setImageData(null),
        OFFSCREEN_MEDIA_RELEASE_DELAY_MS
      );
      return () => window.clearTimeout(releaseTimer);
    }

    let active = true;
    const getData = (source: string) => providerInstanceId
      ? GetProviderAttachmentData(providerInstanceId, source)
      : GetAttachmentData(source);
    if (attachment.thumbnail && attachment.thumbnail !== attachment.url) {
      getData(attachment.thumbnail)
        .then((data) => { if (active) setImageData(data); })
        .catch(() => undefined);
    }
    getData(attachment.url)
      .then((data) => { if (active) setImageData(data); })
      .catch(() => undefined);
    return () => { active = false; };
  }, [attachment.thumbnail, attachment.url, isVisible, providerInstanceId]);

  return (
    <button
      ref={elementRef}
      type="button"
      className={`message-attachment__mosaic-tile relative min-h-0 overflow-hidden bg-muted ${className || ""}`}
      onClick={() => imageData && onOpen()}
      aria-label={attachment.fileName}
    >
      {imageData ? (
        <img src={imageData} alt={attachment.fileName} className="h-full w-full object-cover" />
      ) : (
        <ImageIcon className="absolute left-1/2 top-1/2 h-8 w-8 -translate-x-1/2 -translate-y-1/2 text-muted-foreground" />
      )}
    </button>
  );
}

function VideoLoadingIndicator() {
  const { t } = useTranslation();
  return (
    <span className="pointer-events-none absolute inset-0 z-10 flex items-center justify-center bg-black/30" role="status" aria-label={t("loading")}>
      <Loader2 className="h-8 w-8 animate-spin text-white" aria-hidden="true" />
    </span>
  );
}

function AttachmentVideo({ src, ...props }: React.VideoHTMLAttributes<HTMLVideoElement> & { src: string }) {
  const [loading, setLoading] = useState(true);
  const [media, setMedia] = useState<{ source: string; url: string } | null>(null);

  useEffect(() => {
    setLoading(true);
    if (!src.startsWith("data:")) return;
    try {
      const url = URL.createObjectURL(dataUrlToBlob(src));
      setMedia({ source: src, url });
      return () => URL.revokeObjectURL(url);
    } catch {
      setLoading(false);
      console.error("Failed to decode video attachment");
    }
  }, [src]);

  const url = src.startsWith("data:") ? (media?.source === src ? media.url : undefined) : src;
  return (
    <>
      <video
        {...props}
        src={url}
        onLoadedMetadata={(event) => {
          if (props.preload === "metadata") setLoading(false);
          props.onLoadedMetadata?.(event);
        }}
        onCanPlay={(event) => { setLoading(false); props.onCanPlay?.(event); }}
        onWaiting={(event) => { setLoading(true); props.onWaiting?.(event); }}
        onPlaying={(event) => { setLoading(false); props.onPlaying?.(event); }}
        onError={(event) => { setLoading(false); props.onError?.(event); }}
      />
      {loading && <VideoLoadingIndicator />}
    </>
  );
}

function VisibleVideoAttachment({
  attachment,
  onPlay,
  onDownload,
}: {
  attachment: Attachment;
  onPlay: (preloadedData?: string) => void;
  onDownload: () => void;
}) {
  const { t } = useTranslation();
  const elementRef = useRef<HTMLDivElement>(null);
  const [isVisible, setIsVisible] = useState(false);
  const [videoData, setVideoData] = useState<string | null>(null);
  const [thumbnailData, setThumbnailData] = useState<string | null>(null);
  const [failed, setFailed] = useState(false);
  const [loadAttempt, setLoadAttempt] = useState(0);
  const [hovered, setHovered] = useState(false);

  useEffect(() => {
    const element = elementRef.current;
    if (!element || typeof IntersectionObserver === "undefined") {
      setIsVisible(true);
      return;
    }
    const observer = new IntersectionObserver(([entry]) => setIsVisible(entry.isIntersecting), {
      threshold: 0.01,
    });
    observer.observe(element);
    return () => observer.disconnect();
  }, []);

  useEffect(() => {
    if (!isVisible) {
      const releaseTimer = window.setTimeout(() => {
        setVideoData(null);
        setThumbnailData(null);
        setFailed(false);
      }, OFFSCREEN_MEDIA_RELEASE_DELAY_MS);
      return () => window.clearTimeout(releaseTimer);
    }

    let active = true;
    setFailed(false);

    if (attachment.thumbnail) {
      GetAttachmentData(attachment.thumbnail)
        .then((data) => {
          if (active) setThumbnailData(data);
        })
        .catch(() => undefined);
    }

    const load = async () => {
      try {
        const data = await GetAttachmentData(attachment.url);
        if (active) setVideoData(data);
      } catch (error) {
        console.warn(`[MessageAttachments] Failed to load video ${attachment.url}:`, error);
        if (active) setFailed(true);
      }
    };

    void load();
    return () => {
      active = false;
    };
  }, [attachment.thumbnail, attachment.url, isVisible, loadAttempt]);

  return (
    <div
      ref={elementRef}
      className="message-attachment__video relative rounded-lg overflow-hidden bg-black"
      style={{ width: "320px", height: "200px", contain: "strict" }}
      onMouseEnter={() => setHovered(true)}
      onMouseLeave={() => setHovered(false)}
    >
      <button
        type="button"
        className="w-full h-full flex items-center justify-center relative overflow-hidden"
        onClick={() => onPlay(videoData || undefined)}
        aria-label={`Lire ${attachment.fileName}`}
        disabled={isVisible && !videoData && !failed}
      >
        {videoData ? (
          <AttachmentVideo
            src={videoData}
            muted
            playsInline
            preload="metadata"
            className="h-full w-full object-cover"
            onLoadedMetadata={(event) => {
              const video = event.currentTarget;
              if (Number.isFinite(video.duration) && video.duration > 0) {
                video.currentTime = Math.min(0.25, video.duration / 10);
              }
            }}
          />
        ) : thumbnailData ? (
          <img
            src={thumbnailData}
            alt=""
            className="h-full w-full object-cover filter blur-[1px]"
          />
        ) : (
          <div className="w-full h-full bg-muted flex flex-col items-center justify-center gap-2">
            <Video className="h-12 w-12 text-muted-foreground" />
            {failed && (
              <>
                <span className="max-w-[90%] truncate text-xs text-muted-foreground">{attachment.fileName}</span>
                <button
                  type="button"
                  className="rounded bg-background/70 px-2 py-1 text-xs text-foreground hover:bg-background"
                  onClick={(event) => {
                    event.stopPropagation();
                    setFailed(false);
                    setLoadAttempt((attempt) => attempt + 1);
                  }}
                >
                  Réessayer
                </button>
              </>
            )}
          </div>
        )}

        <div className="absolute inset-0 flex items-center justify-center">
          <div className="bg-black/40 rounded-full p-3 hover:bg-black/60 transition-colors">
            {isVisible && !videoData && !failed
              ? <Loader2 className="h-8 w-8 animate-spin text-white" role="status" aria-label={t("loading")} />
              : <Play className="h-8 w-8 text-white fill-white" />}
          </div>
        </div>
      </button>

      {hovered && (videoData || thumbnailData) && (
        <button
          type="button"
          className="absolute bottom-2 right-2 p-1.5 rounded-full bg-black/40 hover:bg-black/60 transition-colors z-10"
          onClick={(e) => {
            e.stopPropagation();
            onDownload();
          }}
          title="Télécharger"
        >
          <Download className="h-4 w-4 text-white" />
        </button>
      )}
    </div>
  );
}

function MosaicVideoAttachment({
  attachment,
  onPlay,
  className,
}: {
  attachment: Attachment;
  onPlay: (preloadedData?: string) => void;
  className?: string;
}) {
  const { t } = useTranslation();
  const elementRef = useRef<HTMLButtonElement>(null);
  const [isVisible, setIsVisible] = useState(false);
  const [thumbnailData, setThumbnailData] = useState<string | null>(null);
  const [videoPreviewData, setVideoPreviewData] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);

  useEffect(() => {
    const element = elementRef.current;
    if (!element || typeof IntersectionObserver === "undefined") {
      setIsVisible(true);
      return;
    }
    const observer = new IntersectionObserver(([entry]) => setIsVisible(entry.isIntersecting), { threshold: 0.01 });
    observer.observe(element);
    return () => observer.disconnect();
  }, []);

  useEffect(() => {
    if (!isVisible) {
      const releaseTimer = window.setTimeout(() => {
        setThumbnailData(null);
        setVideoPreviewData(null);
      }, OFFSCREEN_MEDIA_RELEASE_DELAY_MS);
      return () => window.clearTimeout(releaseTimer);
    }
    let active = true;
    setLoading(true);
    if (attachment.thumbnail) {
      GetAttachmentData(attachment.thumbnail)
        .then((data) => { if (active) setThumbnailData(data); })
        .catch(() => undefined);
    }
    GetAttachmentData(attachment.url)
      .then((data) => { if (active) setVideoPreviewData(data); })
      .catch(() => undefined)
      .finally(() => { if (active) setLoading(false); });
    return () => { active = false; };
  }, [attachment.thumbnail, attachment.url, isVisible]);

  return (
    <button
      ref={elementRef}
      type="button"
      className={`message-attachment__mosaic-video relative min-h-0 overflow-hidden bg-black ${className || ""}`}
      onClick={() => onPlay(videoPreviewData || undefined)}
      disabled={loading && !videoPreviewData}
      aria-label={`Lire ${attachment.fileName}`}
    >
      {videoPreviewData ? (
        <AttachmentVideo
          src={videoPreviewData}
          muted
          playsInline
          preload="metadata"
          className="h-full w-full object-cover"
          onLoadedMetadata={(event) => {
            const video = event.currentTarget;
            if (Number.isFinite(video.duration) && video.duration > 0) {
              video.currentTime = Math.min(0.25, video.duration / 10);
            }
          }}
        />
      ) : thumbnailData ? (
        <img src={thumbnailData} alt="" className="h-full w-full object-cover filter blur-[1px]" />
      ) : (
        <Video className="absolute left-1/2 top-1/2 h-10 w-10 -translate-x-1/2 -translate-y-1/2 text-white/60" />
      )}
      <span className="absolute left-1/2 top-1/2 flex h-12 w-12 -translate-x-1/2 -translate-y-1/2 items-center justify-center rounded-full bg-black/60 text-white shadow-lg">
        {loading && !videoPreviewData
          ? <Loader2 className="h-7 w-7 animate-spin" role="status" aria-label={t("loading")} />
          : <Play className="h-7 w-7 fill-white" />}
      </span>
    </button>
  );
}

export function MessageAttachments({
  attachments,
  conversationID,
  messageID,
  isFromMe,
  layout = "bubble",
  showToast,
  galleryMessages,
  messageHandlers,
  providerInstanceId,
  protocol,
  currentUserId,
  participantNames,
  allMessages,
  isGroupConversation,
}: MessageAttachmentsProps) {
  const { t } = useTranslation();
  const [selectedImage, setSelectedImage] = useState<string | null>(null);
  const [selectedImageIndex, setSelectedImageIndex] = useState<number | null>(null);
  const [selectedOffice, setSelectedOffice] = useState<Attachment | null>(null);
  const [selectedText, setSelectedText] = useState<Attachment | null>(null);
  const [selectedPdf, setSelectedPdf] = useState<string | null>(null);
  const [selectedPdfAttachment, setSelectedPdfAttachment] = useState<Attachment | null>(null);
  const [loadingPdfIndex, setLoadingPdfIndex] = useState<number | null>(null);
  const [isPdfFrameLoading, setIsPdfFrameLoading] = useState(false);
  const [pdfPreviewFailed, setPdfPreviewFailed] = useState(false);
  const [selectedVideo, setSelectedVideo] = useState<string | null>(null);
  const [zoomLevel, setZoomLevel] = useState(1);
  const [panOffset, setPanOffset] = useState({ x: 0, y: 0 });
  const [isDragging, setIsDragging] = useState(false);
  const dragRef = useRef<{ startX: number; startY: number; panX: number; panY: number } | null>(null);

  const resetView = () => { setZoomLevel(1); setPanOffset({ x: 0, y: 0 }); };

  const handleZoomIn = () => setZoomLevel((z) => Math.min(4, Math.round((z + 0.25) * 100) / 100));
  const handleZoomOut = () => {
    setZoomLevel((z) => {
      const next = Math.max(0.5, Math.round((z - 0.25) * 100) / 100);
      if (next <= 1) setPanOffset({ x: 0, y: 0 });
      return next;
    });
  };

  const handlePanMouseDown = (e: React.MouseEvent) => {
    if (zoomLevel <= 1 || e.button !== 0) return;
    e.preventDefault();
    dragRef.current = { startX: e.clientX, startY: e.clientY, panX: panOffset.x, panY: panOffset.y };
    setIsDragging(true);
  };

  const handlePanMouseMove = (e: React.MouseEvent) => {
    if (!dragRef.current) return;
    setPanOffset({
      x: dragRef.current.panX + (e.clientX - dragRef.current.startX),
      y: dragRef.current.panY + (e.clientY - dragRef.current.startY),
    });
  };

  const handlePanMouseUp = () => {
    dragRef.current = null;
    setIsDragging(false);
  };
  const [hoveredIndex, setHoveredIndex] = useState<number | null>(null);
  const attachmentsElementRef = useRef<HTMLDivElement>(null);
  const [isVisible, setIsVisible] = useState(false);
  // Increment to force a re-render when the module-level cache is updated.
  const [, setCacheVersion] = useState(0);
  const bumpCache = (_url: string, _success: boolean) => {
    setCacheVersion((v) => v + 1);
  };

  const closePdfPreview = () => {
    setSelectedPdf(null);
    setSelectedPdfAttachment(null);
    setIsPdfFrameLoading(false);
    setPdfPreviewFailed(false);
  };

  const handlePdfReady = useCallback(() => {
    setIsPdfFrameLoading(false);
    setPdfPreviewFailed(false);
  }, []);

  const handlePdfPreviewError = useCallback((error: unknown) => {
    console.error("Failed to render PDF preview:", error);
    setIsPdfFrameLoading(false);
    setPdfPreviewFailed(true);
  }, []);

  // Parse and deduplicate attachments using useMemo to avoid re-parsing on every render
  const parsedAttachments = useMemo(() => {
    if (!attachments || attachments.trim() === "") {
      return [];
    }

    let parsed: Attachment[] = [];
    try {
      parsed = JSON.parse(attachments);
    } catch (e) {
      console.error("[MessageAttachments] Failed to parse attachments:", e, "Raw attachments:", attachments);
      return [];
    }

    if (parsed.length === 0) {
      return [];
    }

    const uniqueAttachments: Attachment[] = [];
	const seenAttachmentURLs = new Set<string>();
    for (const attachment of parsed) {
	  const identity = (isStructuredAdaptiveCardAttachment(attachment) || isStructuredEventCardAttachment(attachment)) ? `card:${attachment.cardJson}` : attachment.url;
	  if (!seenAttachmentURLs.has(identity)) {
		seenAttachmentURLs.add(identity);
        uniqueAttachments.push(attachment);
      }
    }
    return uniqueAttachments;
  }, [attachments]);

  useEffect(() => {
    const element = attachmentsElementRef.current;
    if (!element || typeof IntersectionObserver === "undefined") {
      setIsVisible(true);
      return;
    }
    const observer = new IntersectionObserver(([entry]) => setIsVisible(entry.isIntersecting), {
      rootMargin: "200px 0px",
    });
    observer.observe(element);
    return () => observer.disconnect();
  }, []);

  useEffect(() => {
    if (!isVisible || parsedAttachments.length === 0) return;
  }, [isVisible, parsedAttachments]);

  if (parsedAttachments.length === 0) {
    return null;
  }

  const handleDownload = async (attachment: Attachment) => {
    try {
      const savedPath = await SaveAttachmentToFile(attachment.url, attachment.fileName);
      if (!savedPath) return; // user cancelled the dialog
      showToast?.(t("file_saved"), "success", {
        label: t("open_file"),
        onClick: () => OpenFile(savedPath).catch(console.error),
      });
    } catch (error) {
      console.error("Failed to download attachment:", error);
      if (/^https?:\/\//i.test(attachment.url)) {
        try {
          await BrowserOpenURL(attachment.url);
          showToast?.(t("file_opened_in_browser"), "success");
          return;
        } catch (browserError) {
          console.error("Failed to open attachment URL:", browserError);
        }
      }
      showToast?.(t("file_save_error"), "error");
    }
  };

  const handlePlayVideo = async (attachment: Attachment, preloadedData?: string) => {
    setSelectedImageIndex(visualMediaAttachments.indexOf(attachment));
    if (preloadedData) {
      setSelectedVideo(preloadedData);
      return;
    }
    try {
      const dataUrl = await GetAttachmentData(attachment.url);
      setSelectedVideo(dataUrl);
    } catch (error) {
      console.error("Failed to load video:", error);
      _attachmentFailedUrls.add(attachment.url);
      bumpCache(attachment.url, false);
    }
  };

  const handlePdfClick = async (attachment: Attachment, index: number) => {
    if (getFileKind(attachment.fileName, attachment.mimeType) === "pdf" && attachment.url && loadingPdfIndex === null) {
      const url = attachment.url;
      setLoadingPdfIndex(index);
      try {
        const dataUrl = await GetAttachmentData(url);
        if (dataUrl) {
          setSelectedPdf(dataUrl);
          setSelectedPdfAttachment(attachment);
          setPdfPreviewFailed(false);
          setIsPdfFrameLoading(true);
        }
      } catch (error) {
        console.error("Failed to load PDF:", error);
        if (/^https?:\/\//i.test(url)) {
          try {
            BrowserOpenURL(url);
          } catch (browserError) {
            console.error("Failed to open PDF URL:", browserError);
          }
        }
      } finally {
        setLoadingPdfIndex(null);
      }
    }
  };

  const imageAttachments = parsedAttachments.filter((attachment) =>
    attachment.type === "image" || attachment.mimeType?.startsWith("image/")
  );
  const visualMediaAttachments = parsedAttachments.filter((attachment) =>
    attachment.type === "image" || attachment.mimeType?.startsWith("image/") ||
    attachment.type === "video" || attachment.mimeType?.startsWith("video/")
  );
  const isMediaMosaic = visualMediaAttachments.length > 1 && visualMediaAttachments.length === parsedAttachments.length;

  const openFullSizeImage = async (attachment: Attachment, index?: number) => {
    try {
      const data = providerInstanceId
        ? await GetProviderAttachmentData(providerInstanceId, attachment.url)
        : await GetAttachmentData(attachment.url);
      setSelectedVideo(null);
      setSelectedImage(data);
      if (index !== undefined) setSelectedImageIndex(index);
    } catch (error) {
      console.error("Failed to load full-size image:", error);
      if (!attachment.thumbnail) return;
      try {
        const fallback = providerInstanceId
          ? await GetProviderAttachmentData(providerInstanceId, attachment.thumbnail)
          : await GetAttachmentData(attachment.thumbnail);
        setSelectedVideo(null);
        setSelectedImage(fallback);
        if (index !== undefined) setSelectedImageIndex(index);
      } catch (fallbackError) {
        console.error("Failed to load image fallback:", fallbackError);
      }
    }
  };

  const openMosaicVideo = async (attachment: Attachment, index: number, preloadedData?: string) => {
    if (preloadedData) {
      setSelectedImage(null);
      setSelectedVideo(preloadedData);
      setSelectedImageIndex(index);
      return;
    }
    try {
      const data = await GetAttachmentData(attachment.url);
      setSelectedImage(null);
      setSelectedVideo(data);
      setSelectedImageIndex(index);
    } catch (error) {
      console.error("Failed to load gallery video:", error);
    }
  };

  const navigateMosaic = async (direction: -1 | 1) => {
    if (selectedImageIndex === null || visualMediaAttachments.length < 2) return;
    resetView();
    const nextIndex = (selectedImageIndex + direction + visualMediaAttachments.length) % visualMediaAttachments.length;
    const attachment = visualMediaAttachments[nextIndex];
    try {
      const data = await GetAttachmentData(attachment.url);
      const isVideoAttachment = attachment.type === "video" || attachment.mimeType?.startsWith("video/");
      setSelectedImage(isVideoAttachment ? null : data);
      setSelectedVideo(isVideoAttachment ? data : null);
      setSelectedImageIndex(nextIndex);
    } catch {
      if (!attachment.thumbnail) return;
      try {
        const fallback = await GetAttachmentData(attachment.thumbnail);
        setSelectedVideo(null);
        setSelectedImage(fallback);
        setSelectedImageIndex(nextIndex);
      } catch {
        // Keep the current photo visible when neither source is available.
      }
    }
  };

  const galleryMessageAt = (index: number) => galleryMessages?.length === 1 ? galleryMessages[0] : galleryMessages?.[index];
  const selectedGalleryMessage = selectedImageIndex === null ? undefined : galleryMessageAt(selectedImageIndex);
  const selectedGalleryAttachment = selectedImageIndex === null ? undefined : visualMediaAttachments[selectedImageIndex];
  const renderMediaActions = (mediaMessage: models.Message, attachment: Attachment, className: string, closePreview = false) => (
    <div className={className} onClick={(event) => event.stopPropagation()}>
      <MessageActions
        aiMessage={mediaMessage.isDeleted ? undefined : mediaMessage}
        isFromMe={mediaMessage.isFromMe}
        hasAttachments
        onEdit={() => undefined}
        showEdit={false}
        onDownload={() => { void handleDownload(attachment); }}
        onCopy={closePreview && selectedImage ? () => {
          void copyImageToClipboard(selectedImage)
            .then(() => showToast?.(t("image_copied"), "success"))
            .catch(() => showToast?.(t("image_copy_error"), "error"));
        } : undefined}
        onDelete={() => {
          if (closePreview) {
            setSelectedImage(null);
            setSelectedVideo(null);
            setSelectedImageIndex(null);
          }
          messageHandlers!.onDeleteClick(mediaMessage);
        }}
        onReply={() => {
          if (closePreview) {
            setSelectedImage(null);
            setSelectedVideo(null);
            setSelectedImageIndex(null);
          }
          messageHandlers!.onReplyClick(mediaMessage);
        }}
        onForward={() => messageHandlers!.onForwardClick(mediaMessage)}
        onPin={() => messageHandlers!.onPinClick(mediaMessage)}
        isPinned={messageHandlers!.isMessagePinned(mediaMessage)}
        onReact={(emoji) => messageHandlers!.onReaction(mediaMessage, emoji)}
        onStartThread={() => messageHandlers!.onThreadClick(mediaMessage.protocolMsgId, mediaMessage)}
        currentReactions={(mediaMessage.reactions || []).filter((reaction) => sameUserId(reaction.userId, currentUserId)).map((reaction) => reaction.emoji)}
        messageId={getMessageDomId(mediaMessage)}
        openActionsMessageId={getMessageDomId(mediaMessage)}
        provider={protocol}
        instanceId={providerInstanceId}
        className="shadow-xl [&_button]:h-9 [&_button]:w-9"
      />
    </div>
  );
  const galleryActions = selectedGalleryMessage && selectedGalleryAttachment && messageHandlers
    ? renderMediaActions(selectedGalleryMessage, selectedGalleryAttachment, "message-attachment__gallery-actions", true)
    : null;
  const galleryReactions = selectedGalleryMessage?.reactions?.length ? (
    <div className="message-attachment__gallery-reactions rounded-lg bg-black/65 px-2 py-1 shadow-lg backdrop-blur-sm">
      <MessageReactions
        message={selectedGalleryMessage}
        reactions={selectedGalleryMessage.reactions}
        isGroup={isGroupConversation}
        participantNames={participantNames}
        currentUserId={currentUserId}
        providerInstanceId={providerInstanceId}
        allMessages={allMessages}
        onReactionClick={(emoji) => messageHandlers?.onReaction(selectedGalleryMessage, emoji)}
        className="mt-0"
      />
    </div>
  ) : null;

  return (
    <>
      <div ref={attachmentsElementRef} className="message-attachments">
      {isMediaMosaic ? (
        <div
          className="message-attachment__mosaic relative mt-2 grid h-[260px] w-[320px] grid-cols-2 grid-rows-2 gap-0.5 overflow-hidden rounded-lg bg-background/30"
          aria-label={`${visualMediaAttachments.length} médias`}
        >
          {visualMediaAttachments.slice(0, 4).map((attachment, index) => {
            const tileClass = visualMediaAttachments.length === 2 ? "row-span-2" : visualMediaAttachments.length === 3 && index === 0 ? "row-span-2" : "";
            const isVideoAttachment = attachment.type === "video" || attachment.mimeType?.startsWith("video/");
            const mediaMessage = galleryMessageAt(index);
            return (
              <div key={`${attachment.url}-${index}`} className={`group/media relative min-h-0 ${tileClass}`}>
                {isVideoAttachment ? (
                  <MosaicVideoAttachment
                    attachment={attachment}
                    onPlay={(preloadedData) => {
                      setSelectedImageIndex(index);
                      void openMosaicVideo(attachment, index, preloadedData);
                    }}
                    className="h-full w-full"
                  />
                ) : (
                  <MosaicImageAttachment
                    attachment={attachment}
                    providerInstanceId={providerInstanceId}
                    onOpen={() => { void openFullSizeImage(attachment, index); }}
                    className="h-full w-full"
                  />
                )}
                {mediaMessage && messageHandlers && renderMediaActions(
                  mediaMessage,
                  attachment,
                  "absolute left-1 top-1 z-20 opacity-0 transition-opacity group-hover/media:opacity-100 group-focus-within/media:opacity-100 [&_button]:!h-7 [&_button]:!w-7",
                )}
              </div>
            );
          })}
          <div className="message-attachment__photo-count pointer-events-none absolute bottom-2 right-2 z-10 rounded-full bg-black/70 px-2.5 py-1 text-xs font-semibold text-white shadow">
            {visualMediaAttachments.length} {imageAttachments.length === visualMediaAttachments.length ? "photos" : "médias"}
          </div>
          {visualMediaAttachments.length > 4 && (
            <div className="message-attachment__overflow-count pointer-events-none absolute bottom-0 right-0 flex h-1/2 w-1/2 items-center justify-center bg-black/55 text-2xl font-semibold text-white">
              +{visualMediaAttachments.length - 3}
            </div>
          )}
        </div>
      ) : (
      <div className="mt-2 space-y-2">
        {parsedAttachments.map((attachment, index) => {
		  if (isStructuredAdaptiveCardAttachment(attachment) && attachment.cardJson) {
			return <StructuredAdaptiveCard key={`adaptive-card-${index}`} cardJson={attachment.cardJson} title={attachment.fileName} icon={attachment.thumbnail} />;
		  }
		  if (isStructuredEventCardAttachment(attachment) && attachment.cardJson) {
			return <StructuredEventCard key={`event-card-${index}`} cardJson={attachment.cardJson} providerInstanceId={providerInstanceId} />;
		  }
          if (attachment.type === "contact") {
            const name = attachment.contactName?.trim() || t("contact");
            const initials = name
              .split(/\s+/)
              .filter(Boolean)
              .slice(0, 2)
              .map((part) => part[0]?.toLocaleUpperCase())
              .join("");
            return (
              <div
                key={`${attachment.url}-${index}`}
                className="w-fit min-w-[300px] max-w-full overflow-hidden rounded-xl border border-border/70 bg-background/80 shadow-sm"
              >
                <div className="flex items-center gap-3 p-4">
                  <div className="flex h-12 w-12 shrink-0 items-center justify-center rounded-full bg-emerald-500/15 text-sm font-semibold text-emerald-600 dark:text-emerald-400">
                    {initials || <UserRound className="h-6 w-6" />}
                  </div>
                  <div className="min-w-0 max-w-[360px]">
                    <p className="break-words text-sm font-semibold text-foreground">{name}</p>
                    <p className="mt-0.5 text-xs text-muted-foreground">{t("shared_contact")}</p>
                  </div>
                </div>
                {attachment.contactPhones && attachment.contactPhones.length > 0 && (
                  <div className="border-t border-border/70 px-2 py-2">
                    {attachment.contactPhones.map((phone) => (
                      <button
                        key={phone}
                        type="button"
                        className="flex w-full items-center gap-3 rounded-lg px-2 py-2 text-left text-sm transition-colors hover:bg-muted/70"
                        onClick={() => BrowserOpenURL(`tel:${phone.replace(/[^+\d]/g, "")}`)}
                      >
                        <Phone className="h-4 w-4 shrink-0 text-emerald-600 dark:text-emerald-400" />
                        <span className="min-w-0 flex-1 truncate font-medium">{phone}</span>
                        <span className="text-xs text-muted-foreground">{t("contact_call")}</span>
                      </button>
                    ))}
                  </div>
                )}
              </div>
            );
          }

          if (attachment.type === "location" && attachment.latitude !== undefined && attachment.longitude !== undefined) {
            const liveActive = attachment.isLive && (!attachment.expiresAt || new Date(attachment.expiresAt).getTime() > Date.now());
            return (
              <div key={`${attachment.url}-${index}`} className="w-[320px] max-w-full overflow-hidden rounded-lg border border-border bg-background/60 shadow-sm">
                <iframe
                  title={attachment.locationName || t("location_map")}
                  src={openStreetMapEmbedURL(attachment.latitude, attachment.longitude)}
                  className="h-44 w-full border-0 bg-muted"
                  loading="lazy"
                  referrerPolicy="no-referrer"
                />
                <button
                  type="button"
                  className="flex w-full items-start gap-3 p-3 text-left transition-colors hover:bg-muted/60"
                  onClick={() => BrowserOpenURL(attachment.url)}
                >
                  <MapPin className="mt-0.5 h-5 w-5 shrink-0 text-red-500" />
                  <span className="min-w-0 flex-1">
                    <span className="flex items-center gap-2 text-sm font-medium">
                      {attachment.locationName || t("shared_location")}
                      {attachment.isLive && (
                        <span className={`rounded-full px-2 py-0.5 text-[10px] font-semibold uppercase ${liveActive ? "bg-red-500 text-white" : "bg-muted text-muted-foreground"}`}>
                          {liveActive ? t("live_location") : t("live_location_ended")}
                        </span>
                      )}
                    </span>
                    {attachment.address && <span className="mt-0.5 block text-xs text-muted-foreground">{attachment.address}</span>}
                    <span className="mt-1 block text-[11px] text-muted-foreground">
                      {attachment.latitude.toFixed(5)}, {attachment.longitude.toFixed(5)}
                      {attachment.accuracy ? ` · ±${attachment.accuracy} m` : ""}
                    </span>
                    {attachment.locationUpdatedAt && attachment.isLive && (
                      <span className="mt-1 block text-[11px] text-muted-foreground">
                        {t("location_updated", { time: new Date(attachment.locationUpdatedAt).toLocaleString() })}
                      </span>
                    )}
                    <span className="mt-1 block text-xs font-medium text-primary">OpenStreetMap ↗</span>
                  </span>
                </button>
              </div>
            );
          }

          // Use VoiceMessage for voice messages (type "voice" or audio files that are likely voice messages)
          // Check type "voice" first, then check if it's a small audio file
          if (attachment.type === "voice") {
            return (
              <VoiceMessage
                key={`${attachment.url}-${index}`}
                attachment={{
                  url: attachment.url,
                  duration: (attachment as any).duration,
                  fileName: attachment.fileName,
                  mimeType: attachment.mimeType,
                  transcription: attachment.transcription
                }}
                onDownload={() => { void handleDownload(attachment); }}
                conversationID={conversationID}
                messageID={messageID}
                providerInstanceId={providerInstanceId}
                isFromMe={isFromMe}
                layout={layout}
              />
            )
          }

          // Also check for small audio files that are likely voice messages
          if (attachment.type === "audio" && attachment.fileSize < 5 * 1024 * 1024) {
            return (
              <VoiceMessage
                key={`${attachment.url}-${index}`}
                attachment={{
                  url: attachment.url,
                  duration: (attachment as any).duration,
                  fileName: attachment.fileName,
                  mimeType: attachment.mimeType,
                  transcription: attachment.transcription
                }}
                onDownload={() => { void handleDownload(attachment); }}
                conversationID={conversationID}
                messageID={messageID}
                providerInstanceId={providerInstanceId}
                isFromMe={isFromMe}
                layout={layout}
              />
            )
          }

          const Icon = getFileIcon(attachment.fileName, attachment.mimeType, attachment.type);
          const isImage = attachment.type === "image" || attachment.mimeType?.startsWith("image/");
          const isVideo = attachment.type === "video" || attachment.mimeType?.startsWith("video/");
          const isAudio = attachment.type === "audio";
          const isPdf = getFileKind(attachment.fileName, attachment.mimeType) === "pdf";
          const hasTextPreview = isTextPreview(attachment.fileName, attachment.mimeType);
          const audioUrl = getCachedAttachment(attachment.url);

          return (
            <div
              key={`${attachment.url}-${index}`}
              className="relative group flex justify-start"
              onMouseEnter={() => setHoveredIndex(index)}
              onMouseLeave={() => setHoveredIndex(null)}
            >
              {isImage ? (
                <VisibleImageAttachment
                  attachment={attachment}
                  messageID={messageID}
                  providerInstanceId={providerInstanceId}
                  onOpen={() => {
                    void openFullSizeImage(attachment, visualMediaAttachments.indexOf(attachment));
                  }}
                  onDownload={() => { void handleDownload(attachment); }}
                />
              ) : isVideo ? (
                <VisibleVideoAttachment
                  attachment={attachment}
                  onPlay={(preloadedData) => { void handlePlayVideo(attachment, preloadedData); }}
                  onDownload={() => { void handleDownload(attachment); }}
                />
              ) : isAudio ? (
                <div
                  className={`flex flex-col gap-2 p-3 rounded-lg border ${isFromMe && layout === "bubble"
                    ? "bg-own-message-foreground/5 text-own-message-foreground border-own-message-foreground/15"
                    : "bg-muted text-foreground border-border"
                    } max-w-xs`}
                >
                  <div className="flex items-center gap-3">
                    <Icon className="h-8 w-8 shrink-0" />
                    <div className="flex-1 min-w-0">
                      <p className="text-sm font-medium truncate">
                        {attachment.fileName || `Audio.${getFileExtension(attachment.fileName)}`}
                      </p>
                      {attachment.fileSize > 0 && (
                        <p className="text-xs opacity-70">{formatFileSize(attachment.fileSize)}</p>
                      )}
                    </div>
                  </div>
                  <div className="message-attachment__audio-player h-8 w-full">
                    {audioUrl ? (
                      <audio
                        controls
                        className="w-full h-8"
                        src={audioUrl}
                      >
                        Your browser does not support the audio element.
                      </audio>
                    ) : (
                      <button className="h-8 w-full rounded bg-primary/10 px-2 text-xs opacity-70 text-left underline" onClick={() => GetAttachmentData(attachment.url).then((data) => { cacheAttachment(attachment.url, data); bumpCache(attachment.url, true); }).catch(console.error)}>
                        Load audio
                      </button>
                    )}
                  </div>
                </div>
              ) : isPdf || getOfficeFormat(attachment.fileName, attachment.mimeType) || hasTextPreview ? (
                <div
                  className={`flex items-center gap-3 p-3 rounded-lg border ${isFromMe && layout === "bubble"
                    ? "bg-own-message-foreground/5 text-own-message-foreground border-own-message-foreground/15"
                    : "bg-muted text-foreground border-border"
                    } max-w-xs cursor-pointer hover:opacity-90 transition-opacity`}
                  onClick={() => {
                    if (getOfficeFormat(attachment.fileName, attachment.mimeType)) setSelectedOffice(attachment);
                    else if (hasTextPreview) setSelectedText(attachment);
                    else void handlePdfClick(attachment, index);
                  }}
                  aria-busy={loadingPdfIndex === index}
                >
                  <Icon className="h-8 w-8 shrink-0" />
                  <div className="flex-1 min-w-0">
                    <p className="text-sm font-medium truncate">
                      {attachment.fileName || `File.${getFileExtension(attachment.fileName)}`}
                    </p>
                    {attachment.fileSize > 0 && (
                      <p className="text-xs opacity-70">{formatFileSize(attachment.fileSize)}</p>
                    )}
                  </div>
                  <div className={`flex shrink-0 items-center gap-1 transition-opacity ${hoveredIndex === index || loadingPdfIndex === index ? "opacity-100" : "opacity-0"}`}>
                    <button
                      type="button"
                      className="rounded-full p-1.5 hover:bg-black/10 disabled:cursor-wait"
                      onClick={(event) => {
                        event.stopPropagation();
                        if (getOfficeFormat(attachment.fileName, attachment.mimeType)) setSelectedOffice(attachment);
                        else if (hasTextPreview) setSelectedText(attachment);
                        else void handlePdfClick(attachment, index);
                      }}
                      disabled={loadingPdfIndex !== null}
                      title={t("office_preview")}
                      aria-label={t("office_preview")}
                    >
                      {loadingPdfIndex === index ? <Loader2 className="h-5 w-5 animate-spin" /> : <Eye className="h-5 w-5" />}
                    </button>
                    <button
                      type="button"
                      className="rounded-full p-1.5 hover:bg-black/10"
                      onClick={(event) => { event.stopPropagation(); void handleDownload(attachment); }}
                      title="Télécharger"
                      aria-label="Télécharger"
                    >
                      <Download className="h-5 w-5" />
                    </button>
                  </div>
                </div>
              ) : (
                <div
                  className={`flex items-center gap-3 p-3 rounded-lg border ${isFromMe && layout === "bubble"
                    ? "bg-own-message-foreground/5 text-own-message-foreground border-own-message-foreground/15"
                    : "bg-muted text-foreground border-border"
                    } max-w-xs cursor-pointer hover:opacity-90 transition-opacity`}
                  onClick={() => handleDownload(attachment)}
                >
                  <Icon className="h-8 w-8 shrink-0" />
                  <div className="flex-1 min-w-0">
                    <p className="text-sm font-medium truncate">
                      {attachment.fileName || `File.${getFileExtension(attachment.fileName)}`}
                    </p>
                    {attachment.fileSize > 0 && (
                      <p className="text-xs opacity-70">{formatFileSize(attachment.fileSize)}</p>
                    )}
                  </div>
                  {hoveredIndex === index && (
                    <Download className="h-5 w-5 shrink-0" />
                  )}
                </div>
              )}
            </div>
          );
        })}
      </div>
      )}
      </div>

      <Dialog open={selectedImage !== null} onOpenChange={() => { setSelectedImage(null); setSelectedImageIndex(null); resetView(); }}>
        <DialogContent
          className={`h-[85vh] w-[85vw] max-w-[85vw] max-h-[85vh] p-0 ${galleryActions || galleryReactions ? "top-[calc(50%+45px)] h-[min(85vh,calc(100vh-110px))]" : ""}`}
          onKeyDown={(event) => {
            if (event.key === "ArrowLeft") {
              if (selectedImageIndex === null) return;
              event.preventDefault();
              void navigateMosaic(-1);
            } else if (event.key === "ArrowRight") {
              if (selectedImageIndex === null) return;
              event.preventDefault();
              void navigateMosaic(1);
            } else if (event.key === "+" || event.key === "=") {
              event.preventDefault();
              handleZoomIn();
            } else if (event.key === "-") {
              event.preventDefault();
              handleZoomOut();
            } else if (event.key === "0") {
              event.preventDefault();
              resetView();
            }
          }}
        >
          <DialogTitle className="sr-only">Image Preview</DialogTitle>
          <div className="absolute bottom-full left-1/2 z-30 mb-2 flex max-w-full -translate-x-1/2 flex-col items-center gap-2">
            {galleryActions}
            {galleryReactions}
          </div>
          {selectedImage && (
            <div
              className="relative h-full overflow-hidden"
              style={{ cursor: zoomLevel > 1 ? (isDragging ? "grabbing" : "grab") : "default" }}
              onMouseDown={handlePanMouseDown}
              onMouseMove={handlePanMouseMove}
              onMouseUp={handlePanMouseUp}
              onMouseLeave={handlePanMouseUp}
              onWheel={(e) => {
                e.preventDefault();
                const delta = e.deltaY < 0 ? 0.25 : -0.25;
                setZoomLevel((z) => {
                  const next = Math.min(4, Math.max(0.5, Math.round((z + delta) * 100) / 100));
                  if (next <= 1) setPanOffset({ x: 0, y: 0 });
                  return next;
                });
              }}
            >
              <div className="flex h-full items-center justify-center overflow-hidden">
                <img
                  src={selectedImage}
                  alt="Preview"
                  className="h-full w-full object-contain select-none"
                  style={{
                    transform: `translate(${panOffset.x}px, ${panOffset.y}px) scale(${zoomLevel})`,
                    transformOrigin: "center center",
                    transition: isDragging ? "none" : "transform 0.15s ease",
                  }}
                  draggable={false}
                />
              </div>
              <div className="message-attachment__zoom-controls absolute bottom-3 right-3 z-20 flex gap-1">
                <button
                  type="button"
                  onClick={handleZoomOut}
                  disabled={zoomLevel <= 0.5}
                  className="flex h-9 w-9 items-center justify-center rounded-full bg-black/70 text-white shadow-lg transition hover:bg-black/90 disabled:opacity-40"
                  aria-label="Zoom arrière"
                  title="Zoom arrière (−)"
                >
                  <ZoomOut className="h-5 w-5" />
                </button>
                {(zoomLevel !== 1 || panOffset.x !== 0 || panOffset.y !== 0) && (
                  <button
                    type="button"
                    onClick={resetView}
                    className="flex h-9 min-w-9 items-center justify-center rounded-full bg-black/70 px-2 text-xs font-semibold text-white shadow-lg transition hover:bg-black/90"
                    aria-label="Réinitialiser la vue"
                    title="Réinitialiser la vue (0)"
                  >
                    {Math.round(zoomLevel * 100)}%
                  </button>
                )}
                <button
                  type="button"
                  onClick={handleZoomIn}
                  disabled={zoomLevel >= 4}
                  className="flex h-9 w-9 items-center justify-center rounded-full bg-black/70 text-white shadow-lg transition hover:bg-black/90 disabled:opacity-40"
                  aria-label="Zoom avant"
                  title="Zoom avant (+)"
                >
                  <ZoomIn className="h-5 w-5" />
                </button>
              </div>
              {selectedImageIndex !== null && visualMediaAttachments.length > 1 && (
                <>
                  <button
                    type="button"
                    onClick={() => { void navigateMosaic(-1); }}
                    className="message-attachment__previous-photo absolute left-3 top-1/2 z-20 flex h-14 w-14 -translate-y-1/2 items-center justify-center rounded-full bg-black/70 text-white shadow-lg transition hover:scale-105 hover:bg-black/90"
                    aria-label="Photo précédente"
                    title="Photo précédente"
                  >
                    <ChevronLeft className="h-9 w-9" />
                  </button>
                  <button
                    type="button"
                    onClick={() => { void navigateMosaic(1); }}
                    className="message-attachment__next-photo absolute right-3 top-1/2 z-20 flex h-14 w-14 -translate-y-1/2 items-center justify-center rounded-full bg-black/70 text-white shadow-lg transition hover:scale-105 hover:bg-black/90"
                    aria-label="Photo suivante"
                    title="Photo suivante"
                  >
                    <ChevronRight className="h-9 w-9" />
                  </button>
                  <div className="message-attachment__gallery-position absolute bottom-3 left-1/2 z-20 -translate-x-1/2 rounded-full bg-black/70 px-3 py-1 text-sm font-medium text-white">
                    {selectedImageIndex + 1} / {visualMediaAttachments.length}
                  </div>
                </>
              )}
            </div>
          )}
        </DialogContent>
      </Dialog>

      <Dialog open={selectedVideo !== null} onOpenChange={() => { setSelectedVideo(null); setSelectedImageIndex(null); }}>
        <DialogContent
          className={`max-w-5xl max-h-[90vh] p-0 bg-black border-0 [&>button]:text-white ${galleryActions || galleryReactions ? "top-[calc(50%+45px)] max-h-[calc(100vh-110px)]" : ""}`}
          onKeyDown={(event) => {
            if (selectedImageIndex === null) return;
            if (event.key === "ArrowLeft") {
              event.preventDefault();
              void navigateMosaic(-1);
            } else if (event.key === "ArrowRight") {
              event.preventDefault();
              void navigateMosaic(1);
            }
          }}
        >
          <DialogTitle className="sr-only">Video Preview</DialogTitle>
          <div className="absolute bottom-full left-1/2 z-30 mb-2 flex max-w-full -translate-x-1/2 flex-col items-center gap-2">
            {galleryActions}
            {galleryReactions}
          </div>
          {selectedVideo && (
            <div className="relative">
              <AttachmentVideo
                autoPlay
                controls
                className={`w-full object-contain ${galleryActions || galleryReactions ? "max-h-[calc(100vh-110px)]" : "max-h-[90vh]"}`}
                src={selectedVideo}
                onEnded={() => { if (selectedImageIndex === null) setSelectedVideo(null); }}
              >
                <track kind="captions" />
              </AttachmentVideo>
              {selectedImageIndex !== null && visualMediaAttachments.length > 1 && (
                <>
                  <button
                    type="button"
                    onClick={() => { void navigateMosaic(-1); }}
                    className="message-attachment__previous-media absolute left-3 top-1/2 z-20 flex h-14 w-14 -translate-y-1/2 items-center justify-center rounded-full bg-black/70 text-white shadow-lg transition hover:scale-105 hover:bg-black/90"
                    aria-label="Média précédent"
                    title="Média précédent"
                  >
                    <ChevronLeft className="h-9 w-9" />
                  </button>
                  <button
                    type="button"
                    onClick={() => { void navigateMosaic(1); }}
                    className="message-attachment__next-media absolute right-3 top-1/2 z-20 flex h-14 w-14 -translate-y-1/2 items-center justify-center rounded-full bg-black/70 text-white shadow-lg transition hover:scale-105 hover:bg-black/90"
                    aria-label="Média suivant"
                    title="Média suivant"
                  >
                    <ChevronRight className="h-9 w-9" />
                  </button>
                  <div className="message-attachment__gallery-position absolute bottom-3 left-1/2 z-20 -translate-x-1/2 rounded-full bg-black/70 px-3 py-1 text-sm font-medium text-white">
                    {selectedImageIndex + 1} / {visualMediaAttachments.length}
                  </div>
                </>
              )}
            </div>
          )}
        </DialogContent>
      </Dialog>

      <Dialog open={selectedOffice !== null} onOpenChange={(open) => { if (!open) setSelectedOffice(null); }}>
        <DialogContent className="flex h-[90vh] w-[95vw] max-w-6xl flex-col gap-3 p-4" aria-describedby={undefined}>
          <div className="flex items-center gap-3 pr-8">
            <DialogTitle className="min-w-0 flex-1 truncate">{selectedOffice?.fileName || t("office_preview")}</DialogTitle>
            <button type="button" aria-label={t("download")} onClick={() => { if (selectedOffice) void handleDownload(selectedOffice); }}><Download className="h-5 w-5" /></button>
          </div>
          {selectedOffice && <Suspense fallback={<Loader2 className="m-auto animate-spin" />}>
            <DocumentPreview key={selectedOffice.url} url={selectedOffice.url} format={getOfficeFormat(selectedOffice.fileName, selectedOffice.mimeType)!} providerInstanceId={providerInstanceId} />
          </Suspense>}
        </DialogContent>
      </Dialog>

      <Dialog open={selectedText !== null} onOpenChange={(open) => { if (!open) setSelectedText(null); }}>
        <DialogContent className="flex h-[90vh] w-[95vw] max-w-4xl flex-col gap-3 p-4" aria-describedby={undefined}>
          <div className="flex items-center gap-3 pr-8">
            <DialogTitle className="min-w-0 flex-1 truncate">{selectedText?.fileName || t("office_preview")}</DialogTitle>
            <button type="button" aria-label={t("download")} onClick={() => { if (selectedText) void handleDownload(selectedText); }}><Download className="h-5 w-5" /></button>
          </div>
          {selectedText && <Suspense fallback={<Loader2 className="m-auto animate-spin" />}>
            <TextDocumentPreview key={selectedText.url} url={selectedText.url} kind={getTextPreviewKind(selectedText.fileName, selectedText.mimeType)} providerInstanceId={providerInstanceId} />
          </Suspense>}
        </DialogContent>
      </Dialog>

      <Dialog open={selectedPdf !== null} onOpenChange={(open) => { if (!open) closePdfPreview(); }}>
        <DialogContent className="max-w-6xl max-h-[90vh] p-0">
          <DialogTitle className="sr-only">PDF Preview</DialogTitle>
          {selectedPdf && (
            <div className="relative w-full h-full">
              <button
                onClick={closePdfPreview}
                className="absolute top-2 right-2 z-10 bg-black/50 hover:bg-black/70 text-white rounded-full p-2"
              >
                <X className="h-5 w-5" />
              </button>
              {isPdfFrameLoading && (
                <div className="absolute inset-0 z-[5] flex items-center justify-center bg-background/80" role="status" aria-label={t("loading")}>
                  <Loader2 className="h-10 w-10 animate-spin text-muted-foreground" />
                </div>
              )}
              {pdfPreviewFailed && (
                <div className="absolute inset-0 z-[6] flex flex-col items-center justify-center gap-4 bg-background p-6 text-center">
                  <p className="text-sm text-muted-foreground">{t("pdf_preview_error")}</p>
                  {selectedPdfAttachment && (
                    <button
                      type="button"
                      className="rounded-md bg-primary px-4 py-2 text-sm text-primary-foreground"
                      onClick={() => { void handleDownload(selectedPdfAttachment); }}
                    >
                      {t("download")}
                    </button>
                  )}
                </div>
              )}
              {!pdfPreviewFailed && (
                <PdfPreview dataUrl={selectedPdf} onReady={handlePdfReady} onError={handlePdfPreviewError} />
              )}
            </div>
          )}
        </DialogContent>
      </Dialog>
    </>
  );
}
