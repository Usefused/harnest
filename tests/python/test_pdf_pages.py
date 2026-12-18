"""Page counts come from the page tree, and an unclear file gets no count."""

from __future__ import annotations

import base64
import unittest
import zlib

from harnest._pdf_pages import pdf_page_count
from harnest.asset_inspection import inspect_asset
from harnest.content import File, FileConstraints
from harnest.content_validation import ContentValidationError, validate_inline_content


def _pdf(objects: dict[int, bytes], root: int = 1) -> bytes:
    """Write objects the way most tools do, without a cross-reference table."""

    body = b"".join(b"%d 0 obj\n%s\nendobj\n" % item for item in objects.items())
    return b"%%PDF-1.7\n%strailer\n<< /Root %d 0 R >>\n%%%%EOF\n" % (body, root)


def _tree(pages: int, *, stated: int | None = None) -> dict[int, bytes]:
    """Describe a catalog, one page tree, and its pages."""

    kids = b" ".join(b"%d 0 R" % (number + 3) for number in range(pages))
    return {
        1: b"<< /Type /Catalog /Pages 2 0 R >>",
        2: b"<< /Type /Pages /Count %d /Kids [%s] >>" % (pages if stated is None else stated, kids),
        **{number + 3: b"<< /Type /Page /Parent 2 0 R >>" for number in range(pages)},
    }


def _packed(objects: dict[int, bytes]) -> bytes:
    """Put every object into one compressed stream, as newer files do."""

    header, body = b"", b""
    for number, value in objects.items():
        header += b"%d %d " % (number, len(body))
        body += value + b" "
    stream = zlib.compress(header + body)
    return (
        b"%%PDF-1.7\n9000 0 obj\n<< /Type /ObjStm /Filter /FlateDecode /N %d /First %d >>\nstream\n"
        b"%s\nendstream\nendobj\n9001 0 obj\n<< /Type /XRef /Root 1 0 R >>\nstream\n\nendstream\nendobj\n%%%%EOF\n"
        % (len(objects), len(header), stream)
    )


class PDFPageCountTests(unittest.TestCase):
    def test_pages_are_counted_in_plain_and_compressed_files(self) -> None:
        for write in (_pdf, _packed):
            for pages in (1, 3, 250):
                with self.subTest(write=write.__name__, pages=pages):
                    self.assertEqual(pdf_page_count(write(_tree(pages))), pages)

    def test_an_update_at_the_end_of_the_file_counts(self) -> None:
        changed = _tree(3)
        update = _pdf({2: changed[2], 5: changed[5]})
        self.assertEqual(pdf_page_count(_pdf(_tree(2)) + update), 3)

    def test_text_that_looks_like_structure_is_ignored(self) -> None:
        objects = _tree(2)
        objects[2] = objects[2].replace(b"<< ", rb"<< /Note (/Type /Page \) (nested)) % /Kids [9 0 R]" + b"\n ", 1)
        self.assertEqual(pdf_page_count(_pdf(objects)), 2)
        objects[2] = objects[2].replace(b"/Kids [3", b"/Kid#73 [3")
        self.assertEqual(pdf_page_count(_pdf(objects)), 2)

    def test_unclear_files_get_no_count(self) -> None:
        loop = {**_tree(1), 2: b"<< /Type /Pages /Count 1 /Kids [2 0 R] >>"}
        missing = _tree(2)
        del missing[4]
        bomb = _packed({1: b"0 " * 40_000_000})
        for name, data in {
            "states another number": _pdf(_tree(2, stated=1)),
            "loop": _pdf(loop),
            "missing page": _pdf(missing),
            "no root": _pdf(_tree(1), root=9),
            "unpacks to too much": bomb,
            "open brackets": b"1 0 obj" + b"<<" * 1_000_000,
            "not a pdf": b"hello",
        }.items():
            with self.subTest(name=name):
                self.assertIsNone(pdf_page_count(data))

    def test_max_pages_accepts_short_files_and_refuses_the_rest(self) -> None:
        limit = FileConstraints(max_pages=3)
        for pages, message in ((3, None), (4, "page count exceeds"), (None, "required by policy")):
            data = _pdf(_tree(1, stated=2) if pages is None else _tree(pages))
            value = File(data=base64.b64encode(data).decode(), mediaType="application/pdf")
            with self.subTest(pages=pages):
                if message is None:
                    metadata, _ = validate_inline_content(value, data, (limit,))
                    self.assertEqual(metadata.page_count, pages)
                    continue
                # Without a limit, the same file stays welcome.
                inspect_asset(data, "application/pdf")
                with self.assertRaisesRegex(ContentValidationError, message):
                    validate_inline_content(value, data, (limit,))


if __name__ == "__main__":
    unittest.main()
