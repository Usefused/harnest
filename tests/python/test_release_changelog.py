import tempfile
import textwrap
import unittest
from pathlib import Path

from scripts.finalize_release_changelog import (
    ChangelogError,
    finalize_changelog,
    main,
    validate_release_changelog,
)


class ReleaseChangelogTests(unittest.TestCase):
    def test_authored_notes_move_ahead_of_generated_notes(self):
        source = textwrap.dedent(
            """\
            # Changelog

            ## Unreleased

            ### Runtime architecture

            * Added portable lifecycle hooks.

            ## [0.5.0](https://github.com/Usefused/harnest/compare/v0.4.1...v0.5.0) (2026-09-01)

            ### Features

            * add runtime plugins

            ## [0.4.1](https://example.test/0.4.1) (2026-08-29)
            """
        )

        updated = finalize_changelog(source, "0.5.0")

        self.assertNotIn("## Unreleased", updated)
        self.assertLess(
            updated.index("### Runtime architecture"),
            updated.index("### Features"),
        )
        self.assertEqual(updated.count("## [0.5.0]"), 1)
        validate_release_changelog(updated, "0.5.0")

    def test_empty_unreleased_placeholder_is_removed(self):
        source = "# Changelog\n\n## Unreleased\n\n## [1.2.3](https://example.test)\n\n* Fix\n"

        self.assertEqual(
            finalize_changelog(source, "1.2.3"),
            "# Changelog\n\n## [1.2.3](https://example.test)\n\n* Fix\n",
        )

    def test_changelog_without_authored_notes_is_unchanged(self):
        source = "# Changelog\n\n## [1.2.3](https://example.test)\n"

        self.assertEqual(finalize_changelog(source, "1.2.3"), source)

    def test_unreleased_cannot_cross_published_history(self):
        source = (
            "# Changelog\n\n## Unreleased\n\n* New\n\n"
            "## [1.2.2](https://example.test)\n\n* Old\n\n"
            "## [1.2.3](https://example.test)\n"
        )

        with self.assertRaisesRegex(ChangelogError, "immediately followed"):
            finalize_changelog(source, "1.2.3")

    def test_release_validation_rejects_invalid_version_headings(self):
        cases = (
            (
                "# Changelog\n\n## Unreleased\n\n"
                "## [1.2.3](https://example.test)\n",
                "must match tag version",
            ),
            (
                "# Changelog\n\n## [1.2.3](https://example.test/new)\n\n"
                "## [1.2.3](https://example.test/duplicate)\n",
                "exactly one",
            ),
        )
        for source, message in cases:
            with self.subTest(message=message), self.assertRaisesRegex(
                ChangelogError, message
            ):
                validate_release_changelog(source, "1.2.3")

    def test_restarted_release_line_allows_reused_version_below_retired_history(
        self,
    ) -> None:
        """Accept restarted version lines while ignoring matching headings in retired history."""
        restarted_0_4_0 = textwrap.dedent(
            """\
            # Changelog

            ## Unreleased

            - New active-line feature.

            ## [0.4.0](https://example.test/compare/v0.3.1...v0.4.0) (2026-12-17)

            ### Features

            * add feature

            ## [0.3.1](https://example.test/compare/abc...v0.3.1) (2026-12-16)

            * restart release line

            ## [2.9.0](https://example.test/compare/v2.8.0...v2.9.0) (2026-12-15)

            * retired release

            ## [0.4.0](https://example.test/compare/v0.3.0...v0.4.0) (2026-08-28)

            * historical release
            """
        )
        updated = finalize_changelog(restarted_0_4_0, "0.4.0")
        self.assertNotIn("## Unreleased", updated)
        self.assertLess(
            updated.index("- New active-line feature."),
            updated.index("### Features"),
        )
        self.assertEqual(updated.count("## [0.4.0]"), 2)
        validate_release_changelog(updated, "0.4.0")

        restarted_0_4_1 = textwrap.dedent(
            """\
            # Changelog

            ## Unreleased

            - Patch fix on restarted line.

            ## [0.4.1](https://example.test/compare/v0.4.0...v0.4.1) (2026-12-18)

            ### Fixes

            * fix bug

            ## [0.4.0](https://example.test/compare/v0.3.1...v0.4.0) (2026-12-17)

            ## [0.3.1](https://example.test/compare/abc...v0.3.1) (2026-12-16)

            ## [2.9.0](https://example.test/compare/v2.8.0...v2.9.0) (2026-12-15)

            ## [0.4.1](https://example.test/compare/v0.4.0...v0.4.1) (2026-08-29)

            ## [0.4.0](https://example.test/compare/v0.3.0...v0.4.0) (2026-08-28)
            """
        )
        updated_patch = finalize_changelog(restarted_0_4_1, "0.4.1")
        self.assertNotIn("## Unreleased", updated_patch)
        self.assertEqual(updated_patch.count("## [0.4.1]"), 2)
        validate_release_changelog(updated_patch, "0.4.1")

    def test_restarted_release_line_still_rejects_active_duplicates_and_stray_unreleased(
        self,
    ) -> None:
        """Reject duplicate headings in the active line and Unreleased anywhere in the file."""
        active_duplicate = textwrap.dedent(
            """\
            # Changelog

            ## Unreleased

            - Note.

            ## [0.4.0](https://example.test/new) (2026-12-17)

            ## [0.4.0](https://example.test/dup) (2026-12-17)

            ## [0.3.1](https://example.test/0.3.1) (2026-12-16)

            ## [2.9.0](https://example.test/2.9.0) (2026-12-15)

            ## [0.4.0](https://example.test/old) (2026-08-28)
            """
        )
        with self.assertRaisesRegex(ChangelogError, "exactly one"):
            finalize_changelog(active_duplicate, "0.4.0")
        with self.assertRaisesRegex(ChangelogError, "exactly one"):
            validate_release_changelog(
                active_duplicate.replace("## Unreleased\n\n- Note.\n\n", ""),
                "0.4.0",
            )

        stray_unreleased = textwrap.dedent(
            """\
            # Changelog

            ## [0.4.0](https://example.test/new) (2026-12-17)

            ## [0.3.1](https://example.test/0.3.1) (2026-12-16)

            ## [2.9.0](https://example.test/2.9.0) (2026-12-15)

            ## Unreleased
            """
        )
        with self.assertRaisesRegex(ChangelogError, "must match tag version"):
            validate_release_changelog(stray_unreleased, "0.4.0")

    def test_command_derives_release_please_version_and_writes_once(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            changelog = root / "CHANGELOG.md"
            pyproject = root / "pyproject.toml"
            changelog.write_text(
                "# Changelog\n\n## Unreleased\n\n* New\n\n## [2.0.0](https://example.test)\n",
                encoding="utf-8",
            )
            pyproject.write_text('[project]\nname = "harnest"\nversion = "2.0.0"\n')

            result = main(
                ["--changelog", str(changelog), "--pyproject", str(pyproject)]
            )

            self.assertEqual(result, 0)
            self.assertNotIn("Unreleased", changelog.read_text(encoding="utf-8"))


if __name__ == "__main__":
    unittest.main()
