module SilenceList exposing (creatorAndComment)

import Data.SilenceStatus exposing (State(..))
import Expect
import Silences.Types exposing (stateToString)
import Test exposing (Test, describe, test)
import Test.Html.Query as Query
import Test.Html.Selector exposing (text)
import Time
import Views.SilenceList.SilenceView as SilenceView


creatorAndComment : Test
creatorAndComment =
    describe "Silence list rows show the creator and comment"
        (List.map rowTest [ Active, Pending, Expired ])


rowTest : State -> Test
rowTest state =
    test (stateToString state) <|
        \_ ->
            SilenceView.view False
                { id = "silence-1"
                , matchers = []
                , startsAt = Time.millisToPosix 0
                , endsAt = Time.millisToPosix 3600000
                , updatedAt = Time.millisToPosix 0
                , status = { state = state }
                , createdBy = "alice@example.org"
                , comment = "Database maintenance"
                , annotations = Nothing
                }
                |> Query.fromHtml
                |> Expect.all
                    [ Query.has [ text "Created by: alice@example.org" ]
                    , Query.has [ text "Comment: Database maintenance" ]
                    ]
